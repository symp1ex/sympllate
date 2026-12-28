package wordbatch

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/yuin/goldmark/ast"
	gfm "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/util"
)

type markdownEdge uint8

const (
	markdownNoEdge markdownEdge = iota
	markdownOutside
	markdownLabel
	markdownPairOnly
)

type markdownBoundaryRun struct {
	markdownRange
	left, right markdownEdge
}

func markdownTextContainer(node ast.Node) bool {
	switch node.Kind() {
	case ast.KindParagraph, ast.KindTextBlock, ast.KindHeading, gfm.KindTableCell:
		return true
	}
	return false
}

// Goldmark's text segments give us the prose on each side of an inline node.
// Walk through emphasis, but keep the inside and outside of a link separate.
// A line break or another opaque inline node ends the visible text run.
func markdownBoundaryRuns(ctx context.Context, node ast.Node, source []byte) ([]markdownBoundaryRun, error) {
	var runs []markdownBoundaryRun
	var run markdownBoundaryRun
	var parent ast.Node
	groupStart := 0
	afterInline := markdownNoEdge
	flush := func(right, nextLeft markdownEdge) {
		run.right = right
		if parent != nil {
			if run.left == markdownNoEdge {
				run.left = afterInline
			}
			if afterInline > markdownNoEdge && afterInline < markdownPairOnly && run.hasProse(source) {
				afterInline = markdownPairOnly
			}
			runs = append(runs, run)
		}
		run = markdownBoundaryRun{left: nextLeft}
		parent = nil
	}
	separate := func(right, nextLeft markdownEdge) {
		flush(right, nextLeft)
		if right != markdownNoEdge {
			// Continue across formatting around punctuation, then look for
			// paired delimiters on the far side of formatted prose.
			edge := right
			for i := len(runs) - 1; i >= groupStart; i-- {
				if runs[i].right == markdownNoEdge {
					runs[i].right = edge
				}
				if edge != markdownPairOnly && runs[i].hasProse(source) {
					edge = markdownPairOnly
				}
			}
		}
		groupStart = len(runs)
		afterInline = nextLeft
	}
	err := ast.Walk(node, func(child ast.Node, enter bool) (ast.WalkStatus, error) {
		if err := ctx.Err(); err != nil {
			return ast.WalkStop, err
		}
		if child == node {
			return ast.WalkContinue, nil
		}
		if !enter {
			if child.Kind() == ast.KindLink {
				separate(markdownLabel, markdownOutside)
			}
			return ast.WalkContinue, nil
		}
		switch child := child.(type) {
		case *ast.Text:
			if child.IsRaw() {
				separate(markdownNoEdge, markdownNoEdge)
				break
			}
			seg := child.Segment
			if seg.Start < seg.Stop {
				if parent != nil && (parent != child.Parent() || run.end != seg.Start) {
					flush(markdownNoEdge, markdownNoEdge)
				}
				if parent == nil {
					run.start = seg.Start
					parent = child.Parent()
				}
				run.end = seg.Stop
			}
			if child.SoftLineBreak() || child.HardLineBreak() {
				separate(markdownNoEdge, markdownNoEdge)
			}
		case *ast.CodeSpan, *ast.AutoLink:
			separate(markdownOutside, markdownOutside)
			return ast.WalkSkipChildren, nil
		case *ast.Link:
			separate(markdownOutside, markdownLabel)
		case *ast.Emphasis, *gfm.Strikethrough:
		default:
			separate(markdownNoEdge, markdownNoEdge)
			return ast.WalkSkipChildren, nil
		}
		return ast.WalkContinue, nil
	})
	flush(markdownNoEdge, markdownNoEdge)
	return slices.DeleteFunc(runs, func(run markdownBoundaryRun) bool {
		return run.left == markdownNoEdge && run.right == markdownNoEdge
	}), err
}

type markdownBoundaryChar struct {
	markdownRange
	value rune
}

// Keep the byte offsets of visible punctuation, including an original escape
// or entity, so that the renderer sees exactly the original delimiter.
func markdownBoundaryCharAt(raw []byte, start int) markdownBoundaryChar {
	value, size := utf8.DecodeRune(raw[start:])
	end := start + size
	switch value {
	case '\\':
		if end < len(raw) && util.IsPunct(raw[end]) {
			value, end = rune(raw[end]), end+1
		}
	case '&':
		if semi := bytes.IndexByte(raw[end:min(end+32, len(raw))], ';'); semi >= 0 {
			stop := end + semi + 1
			decoded := markdownPlainText(raw[start:stop])
			if r, size := utf8.DecodeRuneInString(decoded); size == len(decoded) && r != utf8.RuneError {
				value, end = r, stop
			}
		}
	}
	return markdownBoundaryChar{markdownRange{start, end}, value}
}

func markdownBoundaryPunctuation(value rune) bool {
	return unicode.IsSpace(value) || unicode.IsPunct(value) || value == '`'
}

func (run markdownBoundaryRun) hasProse(source []byte) bool {
	raw := source[run.start:run.end]
	for pos := 0; pos < len(raw); {
		ch := markdownBoundaryCharAt(raw, pos)
		if !markdownBoundaryPunctuation(ch.value) {
			return true
		}
		pos = ch.end
	}
	return false
}

// A separator directly next to code or a link belongs to that boundary.
// At the edges of a label, separators, literal backticks and unmatched brackets
// can signal that a wrapper or a delimiter moved into the clickable text.
func (run markdownBoundaryRun) inspect(raw []byte) (fixed []markdownRange, signature [3]string) {
	const opens, closes = "([{（［｛", ")]}）］｝"
	var stack, unmatched []markdownBoundaryChar
	var prefixEnd, suffixStart int
	for pos := 0; pos < len(raw); {
		ch := markdownBoundaryCharAt(raw, pos)
		pos = ch.end
		if markdownBoundaryPunctuation(ch.value) {
			if ch.start == prefixEnd {
				prefixEnd = ch.end
			}
		} else {
			suffixStart = ch.end
		}
		switch {
		case strings.ContainsRune(opens, ch.value):
			stack = append(stack, ch)
		case strings.ContainsRune(closes, ch.value):
			if n := len(stack); n != 0 && strings.IndexRune(opens, stack[n-1].value) == strings.IndexRune(closes, ch.value) {
				stack = stack[:n-1]
			} else if run.left != markdownNoEdge || run.right == markdownLabel {
				unmatched = append(unmatched, ch)
			}
		}
	}
	protectEdge := func(start, end int, edge markdownEdge) string {
		if start == end || edge == markdownNoEdge || edge == markdownPairOnly {
			return ""
		}
		if edge == markdownOutside {
			fixed = append(fixed, markdownRange{start, end})
			return string(raw[start:end])
		}
		var label strings.Builder
		for pos := start; pos < end; {
			ch := markdownBoundaryCharAt(raw, pos)
			pos = ch.end
			if strings.ContainsRune("`,.;:!?，。；：！？", ch.value) {
				fixed = append(fixed, ch.markdownRange)
				label.WriteRune(ch.value)
			}
		}
		return label.String()
	}
	left := protectEdge(0, prefixEnd, run.left)
	right := protectEdge(suffixStart, len(raw), run.right)
	if run.right != markdownNoEdge || run.left == markdownLabel {
		unmatched = append(unmatched, stack...)
	}
	byStart := func(a, b markdownRange) int { return a.start - b.start }
	slices.SortFunc(unmatched, func(a, b markdownBoundaryChar) int { return byStart(a.markdownRange, b.markdownRange) })
	var paired strings.Builder
	for _, ch := range unmatched {
		fixed = append(fixed, ch.markdownRange)
		paired.WriteRune(ch.value)
	}
	slices.SortFunc(fixed, byStart)
	return fixed, [3]string{left, right, paired.String()}
}

func (run markdownBoundaryRun) appendProse(spans []markdownRange, source []byte, editable []markdownRange) []markdownRange {
	if len(editable) == 0 {
		return spans
	}
	fixed, _ := run.inspect(source[run.start:run.end])
	for _, span := range editable {
		start := span.start
		for len(fixed) != 0 && run.start+fixed[0].start < span.end {
			part := fixed[0]
			if stop := run.start + part.start; stop > start {
				spans = appendMarkdownProseRange(spans, source, start, stop)
			}
			start = max(start, run.start+part.end)
			if start >= span.end {
				break
			}
			fixed = fixed[1:]
		}
		if start < span.end {
			spans = appendMarkdownProseRange(spans, source, start, span.end)
		}
	}
	return spans
}

// Check the substitutions before accepting a marked response or charging it
// against the output budget. The full document is checked again after parsing.
func (block markdownBlock) safeBoundaries(source []byte) bool {
	index := 0
	for _, run := range block.boundaries {
		for index < len(block.spans) && block.spans[index].end <= run.start {
			index++
		}
		if index == len(block.spans) || block.spans[index].start >= run.end {
			continue
		}
		var proposed bytes.Buffer
		pos := run.start
		for index < len(block.spans) && block.spans[index].start < run.end {
			span := block.spans[index]
			proposed.Write(source[pos:span.start])
			proposed.WriteString(block.translated[index])
			pos = span.end
			index++
		}
		proposed.Write(source[pos:run.end])
		_, before := run.inspect(source[run.start:run.end])
		_, after := run.inspect(proposed.Bytes())
		if before != after {
			return false
		}
	}
	return true
}
