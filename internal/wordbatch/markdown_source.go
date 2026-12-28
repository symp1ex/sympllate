package wordbatch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	gfm "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

var batchMarkdownParser = goldmark.New(
	goldmark.WithExtensions(extension.GFM),
	goldmark.WithParserOptions(parser.WithAttribute()),
).Parser()

const markdownTemplateContent = `(?:[^"'\\]|\\.|"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*')*?`

var markdownTemplate = regexp.MustCompile(
	`(?s)\{\{` + markdownTemplateContent + `\}\}|\{%` + markdownTemplateContent + `%\}|\{\{.*?\}\}|\{%.*?%\}`,
)

type markdownRange struct{ start, end int }

type markdownBlock struct {
	spans      []markdownRange
	boundaries []markdownBoundaryRun
	table      bool
	marked     bool
	translated []string
}

// Parse only the Markdown body. The caller copies this prefix, including any
// UTF-8 BOM and complete YAML front matter, directly to the output.
func markdownBodyStart(source []byte) int {
	start := 0
	if bytes.HasPrefix(source, []byte("\ufeff")) {
		start = len("\ufeff")
	}
	line, rest, found := bytes.Cut(source[start:], []byte("\n"))
	if !found || string(bytes.TrimRight(line, "\r \t")) != "---" {
		return start
	}
	for len(rest) != 0 {
		line, rest, _ = bytes.Cut(rest, []byte("\n"))
		marker := string(bytes.TrimRight(line, "\r \t"))
		if marker == "---" || marker == "..." {
			return len(source) - len(rest)
		}
	}
	return start
}

func markdownBlocks(ctx context.Context, root ast.Node, source []byte, keepHeadings map[ast.Node]bool) ([]markdownBlock, error) {
	templates := markdownTemplate.FindAllIndex(source, -1)
	var blocks []markdownBlock
	lastEnd, spanCount := 0, 0
	err := ast.Walk(root, func(node ast.Node, enter bool) (ast.WalkStatus, error) {
		if err := ctx.Err(); err != nil {
			return ast.WalkStop, err
		}
		if !enter {
			return ast.WalkContinue, nil
		}
		if !markdownTextContainer(node) {
			return ast.WalkContinue, nil
		}
		if keepHeadings[node] {
			return ast.WalkSkipChildren, nil
		}
		block := markdownBlock{table: node.Kind() == gfm.KindTableCell}
		boundaries, err := markdownBoundaryRuns(ctx, node, source)
		if err != nil {
			return ast.WalkStop, err
		}
		block.boundaries = boundaries
		boundaryIndex := 0
		lines := node.Lines()
		lineIndex := 0
		var run markdownRange
		var runParent ast.Node
		flush := func() error {
			if runParent == nil {
				return nil
			}
			for len(templates) > 0 && templates[0][1] <= run.start {
				templates = templates[1:]
			}
			for boundaryIndex < len(boundaries) && boundaries[boundaryIndex].end <= run.start {
				boundaryIndex++
			}
			if boundaryIndex < len(boundaries) && boundaries[boundaryIndex].markdownRange == run {
				editable := appendMarkdownText(nil, source, run, templates)
				block.spans = boundaries[boundaryIndex].appendProse(block.spans, source, editable)
			} else {
				block.spans = appendMarkdownText(block.spans, source, run, templates)
			}
			if spanCount+len(block.spans) > maxTextBlocks {
				return errors.New("Markdown contains too many text fragments")
			}
			return nil
		}
		err = ast.Walk(node, func(child ast.Node, enter bool) (ast.WalkStatus, error) {
			if !enter {
				return ast.WalkContinue, nil
			}
			if err := ctx.Err(); err != nil {
				return ast.WalkStop, err
			}
			switch child := child.(type) {
			case *ast.Text:
				if child.IsRaw() {
					break
				}
				span := child.Segment
				if span.Start == span.Stop {
					break
				}
				previousLine := lineIndex
				for lineIndex < lines.Len() && lines.At(lineIndex).Stop <= span.Start {
					lineIndex++
				}
				if span.Start < lastEnd || span.Stop < span.Start || span.Stop > len(source) ||
					lineIndex == lines.Len() || span.Start < lines.At(lineIndex).Start || span.Stop > lines.At(lineIndex).Stop {
					return ast.WalkStop, errors.New("cannot verify Markdown text positions")
				}
				lastEnd = span.Stop
				// Goldmark can split plain words into multiple adjacent Text
				// nodes around inline parser triggers, including spaces.
				if runParent == child.Parent() && previousLine == lineIndex && run.end == span.Start {
					run.end = span.Stop
					break
				}
				if err := flush(); err != nil {
					return ast.WalkStop, err
				}
				run, runParent = markdownRange{span.Start, span.Stop}, child.Parent()
			case *ast.CodeSpan:
				return ast.WalkSkipChildren, nil
			case *ast.Link:
				if isImplicitMarkdownReference(child.Reference) {
					return ast.WalkSkipChildren, nil
				}
			case *ast.Image:
				if isImplicitMarkdownReference(child.Reference) {
					return ast.WalkSkipChildren, nil
				}
			}
			return ast.WalkContinue, nil
		})
		if err != nil {
			return ast.WalkStop, err
		}
		if err := flush(); err != nil {
			return ast.WalkStop, err
		}
		if len(block.spans) != 0 {
			blocks = append(blocks, block)
			spanCount += len(block.spans)
		}
		return ast.WalkSkipChildren, nil
	})
	return blocks, err
}

func isImplicitMarkdownReference(ref *ast.ReferenceLink) bool {
	return ref != nil && ref.Type != ast.ReferenceLinkFull
}

func appendMarkdownText(spans []markdownRange, source []byte, span markdownRange, templates [][]int) []markdownRange {
	for _, template := range templates {
		if template[0] >= span.end {
			break
		}
		if template[0] > span.start {
			spans = appendMarkdownProse(spans, source, span.start, template[0])
		}
		span.start = max(span.start, template[1])
		if span.start >= span.end {
			return spans
		}
	}
	return appendMarkdownProse(spans, source, span.start, span.end)
}

func appendMarkdownProse(spans []markdownRange, source []byte, start, end int) []markdownRange {
	base := start
	for _, link := range txtLink.FindAllIndex(source[start:end], -1) {
		spans = appendMarkdownProseRange(spans, source, start, base+link[0])
		start = base + link[1]
	}
	return appendMarkdownProseRange(spans, source, start, end)
}

func appendMarkdownProseRange(spans []markdownRange, source []byte, start, end int) []markdownRange {
	value := source[start:end]
	trimmed := bytes.TrimLeftFunc(value, unicode.IsSpace)
	start += len(value) - len(trimmed)
	trimmed = bytes.TrimRightFunc(trimmed, unicode.IsSpace)
	if bytes.ContainsFunc(trimmed, unicode.IsLetter) {
		spans = append(spans, markdownRange{start, start + len(trimmed)})
	}
	return spans
}

func markdownPlainText(raw []byte) string {
	return string(util.ResolveEntityNames(util.ResolveNumericReferences(util.UnescapePunctuations(raw))))
}

func parseBatchMarkdown(body []byte) ast.Node {
	return batchMarkdownParser.Parse(text.NewReader(body))
}

// Compare the tree, ignoring prose and offsets. In particular, link targets,
// reference identifiers, table alignment and the inline nesting must survive.
func markdownStructure(ctx context.Context, root ast.Node, source []byte) ([]string, error) {
	var shape []string
	err := ast.Walk(root, func(node ast.Node, enter bool) (ast.WalkStatus, error) {
		if err := ctx.Err(); err != nil {
			return ast.WalkStop, err
		}
		if value, ok := node.(*ast.Text); ok {
			if enter && (value.SoftLineBreak() || value.HardLineBreak()) {
				shape = append(shape, fmt.Sprintf("break:%t:%t", value.SoftLineBreak(), value.HardLineBreak()))
			}
			return ast.WalkContinue, nil
		}
		if _, ok := node.(*ast.String); ok {
			return ast.WalkContinue, nil
		}
		if !enter {
			shape = append(shape, "/")
			return ast.WalkContinue, nil
		}
		shape = append(shape, node.Kind().String())
		if markdownTextContainer(node) {
			runs, err := markdownBoundaryRuns(ctx, node, source)
			if err != nil {
				return ast.WalkStop, err
			}
			for _, run := range runs {
				_, signature := run.inspect(source[run.start:run.end])
				shape = append(shape, fmt.Sprintf("boundary:%d:%d:%q", run.left, run.right, signature))
			}
		}
		for _, attribute := range node.Attributes() {
			shape = append(shape, fmt.Sprintf("%q=%q", attribute.Name, attribute.Value))
		}
		switch value := node.(type) {
		case *ast.Heading:
			shape = append(shape, fmt.Sprint(value.Level))
		case *ast.Emphasis:
			shape = append(shape, fmt.Sprint(value.Level))
		case *ast.List:
			shape = append(shape, fmt.Sprintf("%c:%d:%t", value.Marker, value.Start, value.IsTight))
		case *gfm.Table:
			shape = append(shape, fmt.Sprint(value.Alignments))
		case *gfm.TableCell:
			shape = append(shape, value.Alignment.String())
		case *gfm.TaskCheckBox:
			shape = append(shape, fmt.Sprint(value.IsChecked))
		case *ast.Link:
			shape = append(shape, markdownLinkShape(value.Destination, value.Title, value.Reference))
		case *ast.Image:
			shape = append(shape, markdownLinkShape(value.Destination, value.Title, value.Reference))
		case *ast.AutoLink:
			shape = append(shape, fmt.Sprintf("%d:%q:%q", value.AutoLinkType, value.URL(source), value.Label(source)))
		case *ast.LinkReferenceDefinition:
			shape = append(shape, fmt.Sprintf("%q:%q:%q", value.Label, value.Destination, value.Title))
		case *ast.RawHTML:
			shape = append(shape, string(value.Segments.Value(source)))
		case *ast.HTMLBlock:
			shape = append(shape, fmt.Sprint(value.HTMLBlockType), string(value.Lines().Value(source)))
			if value.HasClosure() {
				shape = append(shape, string(value.ClosureLine.Value(source)))
			}
		case *ast.CodeBlock:
			shape = append(shape, string(value.Lines().Value(source)))
		case *ast.FencedCodeBlock:
			shape = append(shape, string(value.Lines().Value(source)))
			if value.Info != nil {
				shape = append(shape, string(value.Info.Value(source)))
			}
		case *ast.CodeSpan:
			for child := value.FirstChild(); child != nil; child = child.NextSibling() {
				if code, ok := child.(*ast.Text); ok {
					shape = append(shape, string(code.Value(source)))
				}
			}
			return ast.WalkSkipChildren, nil
		}
		return ast.WalkContinue, nil
	})
	return shape, err
}

func markdownLinkShape(destination, title []byte, reference *ast.ReferenceLink) string {
	var suffix string
	if reference != nil {
		suffix = fmt.Sprintf(":%d:%q", reference.Type, reference.Value)
	}
	return fmt.Sprintf("%q:%q%s", destination, title, suffix)
}

func markdownHeadingText(node ast.Node, source []byte) string {
	var result strings.Builder
	_ = ast.Walk(node, func(child ast.Node, enter bool) (ast.WalkStatus, error) {
		if enter {
			switch value := child.(type) {
			case *ast.Text:
				result.WriteString(markdownPlainText(value.Value(source)))
				if value.SoftLineBreak() || value.HardLineBreak() {
					result.WriteByte(' ')
				}
			case *ast.String:
				result.Write(value.Value)
			case *ast.AutoLink:
				result.Write(value.Label(source))
			}
		}
		return ast.WalkContinue, nil
	})
	return result.String()
}
