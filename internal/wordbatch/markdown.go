package wordbatch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/sympllate/translator/internal/translation"
)

const (
	maxMarkdownInputBytes  = 8 * bytesPerMiB
	maxMarkdownOutputBytes = 16 * bytesPerMiB
	markdownBatchSize      = 64
)

var (
	errMarkdownOutputLimit = errors.New("translated Markdown exceeds the 16 MiB output limit")
	errMarkdownTranslation = errors.New("the translation provider could not translate the Markdown text")
	markdownOrderedPrefix  = regexp.MustCompile(`^[0-9]{1,9}[.)](?:[ \t]|$)`)
)

func (p processor) processMarkdown(ctx context.Context, file *os.File, size int64, directory string, request Request, stage func(string)) (string, []string, error) {
	if size > maxMarkdownInputBytes {
		return "", nil, errors.New("Markdown exceeds the 8 MiB input limit")
	}
	data, err := io.ReadAll(io.LimitReader(contextReader{ctx, file}, maxMarkdownInputBytes+1))
	if ctx.Err() != nil {
		return "", nil, ctx.Err()
	}
	if err != nil {
		return "", nil, errors.New("cannot read the selected Markdown file")
	}
	if len(data) > maxMarkdownInputBytes {
		return "", nil, errors.New("Markdown exceeds the 8 MiB input limit")
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return "", nil, errors.New("cannot parse Markdown: expected UTF-8 text")
	}
	filename := filepath.Base(file.Name())
	prefix := markdownBodyStart(data)
	body := data[prefix:]
	root := parseBatchMarkdown(body)
	keepHeadings, anchors, err := markdownAnchors(ctx, root, body, filename)
	if err != nil {
		return "", nil, err
	}
	blocks, err := markdownBlocks(ctx, root, body, keepHeadings)
	if err != nil {
		return "", nil, err
	}
	output := body
	var warnings []string
	if len(blocks) > 0 {
		structure, err := markdownStructure(ctx, root, body)
		if err != nil {
			return "", nil, err
		}
		stage("translate")
		if err := p.translateMarkdownBlocks(ctx, body, blocks, request, prefix, nil); err != nil {
			return "", nil, err
		}
		stage("save")
		validate := func(candidate []byte) (bool, error) {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			parsed := parseBatchMarkdown(candidate)
			shape, err := markdownStructure(ctx, parsed, candidate)
			if err != nil || !slices.Equal(shape, structure) {
				return false, err
			}
			_, resolved, err := markdownAnchors(ctx, parsed, candidate, filename)
			return slices.Equal(resolved, anchors), err
		}
		var skipped []int
		output, skipped, err = restoreMarkdown(body, blocks, validate)
		if err != nil {
			return "", nil, err
		}
		var retry []int
		for _, i := range skipped {
			if blocks[i].marked && len(blocks[i].boundaries) != 0 {
				retry = append(retry, i)
			}
			clear(blocks[i].translated)
		}
		if len(retry) != 0 {
			stage("translate")
			if err := p.translateMarkdownBlocks(ctx, body, blocks, request, prefix, retry); err != nil {
				return "", nil, err
			}
			stage("save")
			output, skipped, err = restoreMarkdown(body, blocks, validate)
			if err != nil {
				return "", nil, err
			}
		}
		if len(skipped) != 0 {
			warnings = append(warnings, fmt.Sprintf("Kept %d Markdown text block(s) because the translation could not be restored safely", len(skipped)))
		}
	} else {
		stage("save")
	}
	name, err := publish(ctx, directory, filename, ".md", func(dst io.Writer) error {
		reader := io.MultiReader(bytes.NewReader(data[:prefix]), bytes.NewReader(output))
		if _, err := io.Copy(dst, contextReader{ctx, reader}); err != nil {
			return errors.New("cannot write translated Markdown")
		}
		return nil
	})
	if err != nil {
		return "", warnings, err
	}
	return name, warnings, nil
}

type markdownContextTranslator interface {
	TranslateUnsplitBlock(context.Context, string, string, translation.TranslationBlock) (string, error)
}

func (p processor) translateMarkdownBlocks(ctx context.Context, body []byte, blocks []markdownBlock, request Request, prefixBytes int, retry []int) error {
	contextTranslator, _ := p.text.(markdownContextTranslator)
	type fragment struct{ block, index int }
	var pending []fragment
	// Budget actual escaped output plus the sum of positive growth so that
	// any subset of replacements also fits when validation rolls back a block.
	remaining := maxMarkdownOutputBytes - len(body) - prefixBytes
	growth := func(block *markdownBlock, index int) int {
		span := block.spans[index]
		return max(0, len(block.translated[index])-(span.end-span.start))
	}
	prepare := func(block *markdownBlock, index int, value string) error {
		if len(value) > maxMarkdownOutputBytes {
			return errMarkdownOutputLimit
		}
		span := block.spans[index]
		block.translated[index] = markdownReplacement(body[span.start:span.end], value, block.table)
		remaining -= growth(block, index)
		if remaining < 0 {
			return errMarkdownOutputLimit
		}
		return nil
	}
	discard := func(block *markdownBlock) {
		for i := range block.translated {
			remaining += growth(block, i)
		}
		clear(block.translated)
	}
	indices := retry
	if retry == nil {
		indices = make([]int, len(blocks))
		for i := range blocks {
			indices[i] = i
		}
	} else {
		contextTranslator = nil
		for i := range blocks {
			for j := range blocks[i].translated {
				remaining -= growth(&blocks[i], j)
			}
		}
	}
	for _, index := range indices {
		if err := ctx.Err(); err != nil {
			return err
		}
		block := &blocks[index]
		block.marked = false
		block.translated = make([]string, len(block.spans))
		if contextTranslator != nil && len(block.spans) > 1 {
			parts, err := translateMarkedMarkdown(ctx, contextTranslator, body, *block, request, index)
			if err != nil {
				return err
			}
			if parts != nil {
				for i, value := range parts {
					if err := prepare(block, i, value); err != nil {
						return err
					}
				}
				if block.safeBoundaries(body) {
					block.marked = true
					continue
				}
				discard(block)
			}
		}
		for i := range block.spans {
			pending = append(pending, fragment{index, i})
		}
	}

	for offset := 0; offset < len(pending); offset += markdownBatchSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		batch := pending[offset:min(offset+markdownBatchSize, len(pending))]
		input := make([]translation.TranslationBlock, len(batch))
		for i, item := range batch {
			span := blocks[item.block].spans[item.index]
			input[i] = translation.TranslationBlock{ID: fmt.Sprintf("md-%d-%d", item.block+1, item.index+1), Text: markdownPlainText(body[span.start:span.end])}
		}
		result, _, err := p.text.Translate(ctx, request.Source, request.Target, input)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil && !recoverableMarkdownResponse(err) {
			// Provider errors may include source text, endpoints or raw responses.
			return errMarkdownTranslation
		}
		byID := make(map[string]string, len(result))
		for _, value := range result {
			if _, duplicate := byID[value.ID]; duplicate {
				byID[value.ID] = ""
				continue
			}
			byID[value.ID] = value.Text
		}
		for i, item := range batch {
			block := &blocks[item.block]
			if err := prepare(block, item.index, byID[input[i].ID]); err != nil {
				return err
			}
			// A block's fragments are consecutive, even across provider batches.
			if item.index == len(block.spans)-1 && (slices.Contains(block.translated, "") || !block.safeBoundaries(body)) {
				discard(block)
			}
		}
	}
	return ctx.Err()
}

func recoverableMarkdownResponse(err error) bool {
	var protocol *translation.ProtocolError
	var partial *translation.PartialTranslationError
	var block *translation.BlockTranslationError
	return errors.As(err, &protocol) || errors.As(err, &partial) || errors.As(err, &block)
}

func translateMarkedMarkdown(ctx context.Context, provider markdownContextTranslator, body []byte, block markdownBlock, request Request, index int) ([]string, error) {
	var prompt strings.Builder
	markers := make([]string, len(block.spans)-1)
	for i, span := range block.spans {
		value := markdownPlainText(body[span.start:span.end])
		if strings.ContainsAny(value, "⟦⟧") {
			return nil, nil
		}
		if i > 0 {
			marker := fmt.Sprintf("⟦MD%d⟧", i)
			markers[i-1] = marker
			prompt.WriteString(" " + marker + " ")
		}
		prompt.WriteString(value)
	}
	result, err := provider.TranslateUnsplitBlock(ctx, request.Source, request.Target, translation.TranslationBlock{ID: fmt.Sprintf("md-%d", index+1), Text: prompt.String()})
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if errors.Is(err, translation.ErrUnsplitBlockLimit) || recoverableMarkdownResponse(err) {
		return nil, nil
	}
	if err != nil {
		return nil, errMarkdownTranslation
	}
	if len(result) > maxMarkdownOutputBytes {
		return nil, errMarkdownOutputLimit
	}
	parts := make([]string, 0, len(block.spans))
	for _, marker := range markers {
		part, rest, found := strings.Cut(result, marker)
		if !found || !validMarkdownPart(part) || strings.ContainsAny(part, "⟦⟧") {
			return nil, nil
		}
		parts = append(parts, part)
		result = rest
	}
	if !validMarkdownPart(result) || strings.ContainsAny(result, "⟦⟧") {
		return nil, nil
	}
	return append(parts, result), nil
}

func validMarkdownPart(value string) bool {
	return utf8.ValidString(value) && strings.TrimSpace(value) != "" &&
		!strings.ContainsFunc(value, func(r rune) bool {
			return unicode.IsControl(r) && r != '\r' && r != '\n' && r != '\t'
		})
}

func markdownReplacement(raw []byte, value string, table bool) string {
	if !validMarkdownPart(value) {
		return ""
	}
	value = txtInlineBreaks.Replace(strings.TrimSpace(value))
	if value == markdownPlainText(raw) {
		return string(raw)
	}
	ordered := markdownOrderedPrefix.FindStringIndex(value)
	var escaped strings.Builder
	for i, r := range value {
		if strings.ContainsRune("\\`*_~[]<>&#{}", r) || (table && r == '|') ||
			(i == 0 && strings.ContainsRune("-+=", r)) ||
			(ordered != nil && (r == '.' || r == ')') && i < ordered[1]) {
			escaped.WriteByte('\\')
		}
		escaped.WriteRune(r)
	}
	return escaped.String()
}

// Validate the entire reassembled document. On mismatch, bisect the proposed
// edits with a bounded number of reparses, retaining each verified subset.
func restoreMarkdown(body []byte, blocks []markdownBlock, validate func([]byte) (bool, error)) ([]byte, []int, error) {
	var changed []int
	var skipped []int
	for i, block := range blocks {
		if slices.Contains(block.translated, "") {
			skipped = append(skipped, i)
			continue
		}
		for j, span := range block.spans {
			if string(body[span.start:span.end]) != block.translated[j] {
				changed = append(changed, i)
				break
			}
		}
	}
	active := make([]bool, len(blocks))
	output := body
	if len(changed) == 0 {
		return output, skipped, nil
	}
	// Allow enough reparses to isolate a single mismatch even in a large file.
	// Process larger ranges first so one problematic area cannot consume all
	// the checks before other areas have been considered.
	checks := max(12, 2*bits.Len(uint(len(changed)))+1)
	queue := [][]int{changed}
	for len(queue) != 0 && checks > 0 {
		indices := queue[0]
		queue = queue[1:]
		checks--
		for _, index := range indices {
			active[index] = true
		}
		var assembled bytes.Buffer
		position := 0
		for i, block := range blocks {
			if !active[i] {
				continue
			}
			for j, span := range block.spans {
				assembled.Write(body[position:span.start])
				assembled.WriteString(block.translated[j])
				position = span.end
			}
		}
		assembled.Write(body[position:])
		valid, err := validate(assembled.Bytes())
		if err != nil {
			return nil, nil, err
		}
		if valid {
			output = assembled.Bytes()
			continue
		}
		for _, index := range indices {
			active[index] = false
		}
		if len(indices) == 1 {
			skipped = append(skipped, indices[0])
			continue
		}
		middle := len(indices) / 2
		queue = append(queue, indices[:middle], indices[middle:])
	}
	for _, indices := range queue {
		skipped = append(skipped, indices...)
	}
	return output, skipped, nil
}
