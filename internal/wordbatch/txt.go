package wordbatch

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/sympllate/translator/internal/translation"
)

const (
	maxTXTBytes = 8 * bytesPerMiB
	// A supported single-byte encoding can expand to three UTF-8 bytes per byte.
	maxTXTWorkingBytes = 3 * maxTXTBytes
	txtBatchBlocks     = 64
)

var (
	errTXTOutputLimit = errors.New("translated TXT exceeds the 8 MiB output limit")
	txtInlineBreaks   = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ")
	txtLink           = regexp.MustCompile(`(?i)\b(?:[a-z][a-z0-9+.-]*://|www\.|mailto:)[^\s\p{Z}\p{Cc}<>"«»“”‘’]+|[\pL\pN.!#$%&'*+/=?^_\x60{|}~-]+@[\pL\pN-]+(?:\.[\pL\pN-]+)+`)
)

func (p processor) processTXT(ctx context.Context, file *os.File, size int64, directory string, request Request, stage func(string)) (string, []string, error) {
	inputLimit := errors.New("TXT exceeds the 8 MiB input limit")
	if size > maxTXTBytes {
		return "", nil, inputLimit
	}
	data, err := io.ReadAll(io.LimitReader(contextReader{ctx, file}, maxTXTBytes+1))
	if ctx.Err() != nil {
		return "", nil, ctx.Err()
	}
	if err != nil {
		return "", nil, errors.New("cannot read the selected TXT file")
	}
	if len(data) > maxTXTBytes {
		return "", nil, inputLimit
	}
	stage("decode")
	text, source, err := decodeTXT(ctx, data, request.TXTEncoding)
	if err != nil {
		return "", nil, err
	}
	stage("translate")
	text, err = p.translateTXT(ctx, text, request)
	if err != nil {
		return "", nil, err
	}
	stage("save")
	output, fallback, err := encodeTXT(ctx, text, source)
	if err != nil {
		return "", nil, err
	}
	name, err := publish(ctx, directory, filepath.Base(file.Name()), ".txt", func(dst io.Writer) error {
		if _, err := io.Copy(dst, contextReader{ctx, bytes.NewReader(output)}); err != nil {
			return errors.New("cannot write translated TXT")
		}
		return nil
	})
	if err != nil {
		return "", nil, err
	}
	var warnings []string
	if fallback {
		warnings = append(warnings, "Saved as UTF-8 because the original encoding cannot represent the translation")
	}
	return name, warnings, nil
}

type txtSpan struct{ start, end int }

// Only text between links is sent to the provider. Everything outside those spans
// is copied from the source, including the original line separators and indentation.
func txtSpans(ctx context.Context, text string) ([]txtSpan, error) {
	var spans []txtSpan
	add := func(start, end int) {
		fragment := text[start:end]
		trimmed := strings.TrimLeftFunc(fragment, unicode.IsSpace)
		start += len(fragment) - len(trimmed)
		trimmed = strings.TrimRightFunc(trimmed, unicode.IsSpace)
		if strings.ContainsFunc(trimmed, unicode.IsLetter) {
			spans = append(spans, txtSpan{start, start + len(trimmed)})
		}
	}
	for start := 0; start < len(text); {
		end := len(text)
		if separator := strings.IndexAny(text[start:], "\r\n"); separator >= 0 {
			end = start + separator
		}
		fragment := start
		for {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if len(spans) > maxTextBlocks {
				return nil, errors.New("TXT contains too many text blocks")
			}
			link := txtLink.FindStringIndex(text[fragment:end])
			if link == nil {
				add(fragment, end)
				break
			}
			add(fragment, fragment+link[0])
			// Preserve adjacent punctuation verbatim when it could also be part of a URL.
			fragment += link[1]
		}
		start = end + 1
	}
	if len(spans) > maxTextBlocks {
		return nil, errors.New("TXT contains too many text blocks")
	}
	return spans, ctx.Err()
}

func (p processor) translateTXT(ctx context.Context, text string, request Request) (string, error) {
	spans, err := txtSpans(ctx, text)
	if err != nil || len(spans) == 0 {
		return text, err
	}
	var result strings.Builder
	position := 0
	for offset := 0; offset < len(spans); offset += txtBatchBlocks {
		batch := spans[offset:min(offset+txtBatchBlocks, len(spans))]
		blocks := make([]translation.TranslationBlock, len(batch))
		for i, span := range batch {
			blocks[i] = translation.TranslationBlock{ID: "txt-" + strconv.Itoa(offset+i+1), Text: text[span.start:span.end]}
		}
		translated, _, err := p.text.Translate(ctx, request.Source, request.Target, blocks)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if err != nil {
			// Provider errors can include the source or model response.
			return "", errors.New("the translation provider could not translate the TXT text")
		}
		if len(translated) != len(batch) {
			return "", errors.New("the translation provider did not return all TXT text blocks")
		}
		for i, span := range batch {
			value := strings.TrimSpace(translated[i].Text)
			if translated[i].ID != blocks[i].ID || value == "" || !utf8.ValidString(value) {
				return "", errors.New("the translation provider returned an invalid TXT text block")
			}
			if result.Len()+span.start-position+len(value) > maxTXTWorkingBytes {
				return "", errTXTOutputLimit
			}
			result.WriteString(text[position:span.start])
			result.WriteString(txtInlineBreaks.Replace(value))
			position = span.end
		}
	}
	if result.Len()+len(text)-position > maxTXTWorkingBytes {
		return "", errTXTOutputLimit
	}
	result.WriteString(text[position:])
	return result.String(), ctx.Err()
}
