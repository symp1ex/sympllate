package wordbatch

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/sympllate/translator/internal/translation"
)

const (
	wordNamespace    = "http://schemas.openxmlformats.org/wordprocessingml/2006/main"
	strictWord       = "http://purl.oclc.org/ooxml/wordprocessingml/main"
	drawingNamespace = "http://schemas.openxmlformats.org/drawingml/2006/main"
	strictDrawing    = "http://purl.oclc.org/ooxml/drawingml/main"
	vmlNamespace     = "urn:schemas-microsoft-com:vml"
	officeVML        = "urn:schemas-microsoft-com:office:office"
	xmlNamespace     = "http://www.w3.org/XML/1998/namespace"
	maxTextBlocks    = 25_000
)

type textSpan struct {
	start, content, end int
	space               string
	text                string
}

type textBlock struct {
	translation.TranslationBlock
	spans []textSpan
}

type story struct {
	part, root string
	data       []byte
	blocks     []textBlock
	imageIDs   map[string]bool
}

func (s *story) parse(ctx context.Context, index int, findImages bool) error {
	decoder := xml.NewDecoder(contextReader{ctx, bytes.NewReader(s.data)})
	var spans []textSpan
	var text strings.Builder
	flush := func() {
		if value := strings.TrimSpace(text.String()); value != "" {
			block := translation.TranslationBlock{ID: fmt.Sprintf("story-%d-block-%d", index, len(s.blocks)+1), Text: value}
			s.blocks = append(s.blocks, textBlock{TranslationBlock: block, spans: spans})
		}
		spans = nil
		text.Reset()
	}

	depth, paragraphs, roots := 0, 0, 0
	if findImages {
		s.imageIDs = make(map[string]bool)
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		before := int(decoder.InputOffset())
		token, err := decoder.Token()
		if err == io.EOF {
			if roots != 1 {
				return errors.New("missing Word XML root")
			}
			return nil
		}
		if err != nil {
			return errors.New("invalid Word XML")
		}
		switch value := token.(type) {
		case xml.Directive:
			return errors.New("XML directives are unsupported in Word documents")
		case xml.StartElement:
			depth++
			if depth == 1 {
				roots++
				if roots != 1 || !isWord(value.Name) || value.Name.Local != s.root {
					return errors.New("unexpected Word XML root")
				}
			}
			if depth > maxXMLDepth {
				return errors.New("Word XML exceeds the nesting limit")
			}
			if findImages {
				if id := imageRelationshipID(value); id != "" {
					s.imageIDs[id] = true
				}
			}
			if !isWord(value.Name) {
				continue
			}
			switch value.Name.Local {
			case "p":
				flush()
				paragraphs++
			case "t":
				if paragraphs == 0 {
					continue
				}
				content := int(decoder.InputOffset())
				span, err := readTextSpan(decoder, before, content, attr(value, xmlNamespace, "space"), s.data[content-2] == '/')
				if err != nil {
					return err
				}
				depth--
				if span.text != "" {
					spans = append(spans, span)
					text.WriteString(span.text)
				}
			case "tab", "ptab", "br", "cr", "hyperlink", "fldChar", "fldSimple", "instrText", "drawing", "pict", "object", "footnoteReference", "endnoteReference", "sdt":
				flush()
			}
		case xml.EndElement:
			depth--
			if isWord(value.Name) {
				switch value.Name.Local {
				case "p":
					flush()
					paragraphs--
				case "hyperlink", "fldSimple", "sdt":
					flush()
				}
			}
		}
		if len(s.blocks) > maxTextBlocks {
			return errors.New("Word part contains too many text blocks")
		}
	}
}

func isWord(name xml.Name) bool {
	return name.Space == wordNamespace || name.Space == strictWord
}

func readTextSpan(decoder *xml.Decoder, start, content int, space string, empty bool) (textSpan, error) {
	var text strings.Builder
	for {
		end := int(decoder.InputOffset())
		token, err := decoder.Token()
		if err != nil {
			return textSpan{}, errors.New("invalid Word text run")
		}
		switch value := token.(type) {
		case xml.CharData:
			text.Write(value)
		case xml.EndElement:
			if empty {
				return textSpan{}, nil
			}
			return textSpan{start: start, content: content, end: end, text: text.String(), space: space}, nil
		default:
			return textSpan{}, errors.New("unsupported markup inside a Word text run")
		}
	}
}

func imageRelationshipID(element xml.StartElement) string {
	name := element.Name
	var attribute string
	switch {
	case name.Local == "blip" && (name.Space == drawingNamespace || name.Space == strictDrawing),
		name.Local == "svgBlip" && name.Space == "http://schemas.microsoft.com/office/drawing/2016/SVG/main":
		attribute = "embed"
	case name.Space == vmlNamespace && (name.Local == "imagedata" || name.Local == "fill"):
		attribute = "id"
	default:
		return ""
	}
	for _, namespace := range []string{officeRelationships, strictRelationships} {
		if id := attr(element, namespace, attribute); id != "" {
			return id
		}
	}
	if name.Space == vmlNamespace {
		return attr(element, officeVML, "relid")
	}
	return ""
}

// Applies edits by byte offset so namespace prefixes, compatibility markup,
// run properties and all XML unrelated to the translated text stay intact.
func (s *story) write(ctx context.Context, translated map[string]string) ([]byte, error) {
	var output bytes.Buffer
	previous := 0
	for _, block := range s.blocks {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		value := strings.TrimSpace(translated[block.ID])
		if value == "" || !validXMLText(value) {
			return nil, errors.New("provider returned empty or invalid Word text")
		}
		value = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ", "\t", " ").Replace(value)
		if value == block.Text {
			continue
		}
		var source strings.Builder
		for _, span := range block.spans {
			source.WriteString(span.text)
		}
		original := source.String()
		prefix := original[:len(original)-len(strings.TrimLeftFunc(original, unicode.IsSpace))]
		suffix := original[len(strings.TrimRightFunc(original, unicode.IsSpace)):]
		runes := []rune(prefix + value + suffix)
		originalLength := utf8.RuneCountInString(original)
		position, consumed := 0, 0
		for _, span := range block.spans {
			consumed += utf8.RuneCountInString(span.text)
			next := int((int64(consumed)*int64(len(runes)) + int64(originalLength)/2) / int64(originalLength))
			part := string(runes[position:next])
			output.Write(s.data[previous:span.start])
			startTag := s.data[span.start:span.content]
			if len(part) != len(strings.TrimSpace(part)) && span.space != "preserve" {
				startTag = preserveSpace(startTag, span.space)
			}
			output.Write(startTag)
			if err := xml.EscapeText(&output, []byte(part)); err != nil {
				return nil, err
			}
			if output.Len() > maxStoryBytes {
				return nil, errors.New("translated Word XML exceeds its size limit")
			}
			position, previous = next, span.end
		}
	}
	output.Write(s.data[previous:])
	if output.Len() > maxStoryBytes {
		return nil, errors.New("translated Word XML exceeds its size limit")
	}
	return output.Bytes(), nil
}

// Matches complete lexical attributes, including quotes, so an occurrence of
// xml:space inside some other attribute's value cannot be replaced.
var xmlAttribute = regexp.MustCompile(`[[:space:]]+([^[:space:]=<>]+)[[:space:]]*=[[:space:]]*("[^"]*"|'[^']*')`)

func preserveSpace(tag []byte, current string) []byte {
	if current != "" {
		for _, match := range xmlAttribute.FindAllSubmatchIndex(tag, -1) {
			if string(tag[match[2]:match[3]]) == "xml:space" {
				result := append([]byte(nil), tag[:match[4]]...)
				result = append(result, `"preserve"`...)
				return append(result, tag[match[5]:]...)
			}
		}
	}
	result := append([]byte(nil), tag[:len(tag)-1]...)
	return append(result, ` xml:space="preserve">`...)
}

func validXMLText(text string) bool {
	if !utf8.ValidString(text) {
		return false
	}
	for _, ch := range text {
		if (ch < 0x20 && ch != '\t' && ch != '\r' && ch != '\n') || ch == 0xfffe || ch == 0xffff {
			return false
		}
	}
	return true
}
