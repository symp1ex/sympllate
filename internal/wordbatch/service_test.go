package wordbatch

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sympllate/translator/internal/logger"
	"github.com/sympllate/translator/internal/translation"
)

type translateBlocksFunc func(context.Context, []translation.TranslationBlock) ([]translation.TranslatedTextBlock, error)

func (f translateBlocksFunc) Translate(ctx context.Context, _, _ string, blocks []translation.TranslationBlock) ([]translation.TranslatedTextBlock, int, error) {
	results, err := f(ctx, blocks)
	return results, len(blocks), err
}

func prefixTranslation(_ context.Context, blocks []translation.TranslationBlock) ([]translation.TranslatedTextBlock, error) {
	var results []translation.TranslatedTextBlock
	for _, block := range blocks {
		results = append(results, translation.TranslatedTextBlock{ID: block.ID, Text: "Tr: " + block.Text})
	}
	return results, nil
}

func TestDOCXTextAndImageRelationships(t *testing.T) {
	input := filepath.Join(t.TempDir(), "example.docx")
	parts := exampleParts()
	writeFixture(t, input, parts)
	var calls []string
	seen := make(map[string]string)
	worker := processor{
		text: translateBlocksFunc(func(ctx context.Context, blocks []translation.TranslationBlock) ([]translation.TranslatedTextBlock, error) {
			for _, block := range blocks {
				seen[block.ID] = block.Text
			}
			return prefixTranslation(ctx, blocks)
		}),
		image: func(_ context.Context, data []byte, ext, source, target string) ([]byte, string) {
			if ext != ".png" || source != "en" || target != "es" {
				t.Fatalf("unexpected image request: %s, %s, %s", ext, source, target)
			}
			calls = append(calls, string(data))
			switch string(data) {
			case "shared image":
				return []byte("translated image"), "embedded image was partially translated"
			case "no text":
				return nil, ""
			default:
				return nil, "embedded image OCR failed"
			}
		},
		convert: func(context.Context, *os.File) (*os.File, func(), error) {
			t.Fatal("DOCX was passed to the DOC converter")
			return nil, nil, nil
		},
	}
	request := Request{Source: "en", Target: "es"}
	dir := t.TempDir()
	name, warnings, err := worker.process(context.Background(), input, dir, request, func(string) {})
	if err != nil || name != "example.docx" || len(warnings) != 0 || len(calls) != 0 {
		t.Fatalf("disabled: name=%s warnings=%v error=%v OCR=%v", name, warnings, err, calls)
	}
	wantBlocks := map[string]string{
		"story-1-block-1": "Hello, world", "story-1-block-2": "link & label", "story-1-block-3": "Cell text",
		"story-2-block-1": "Header text", "story-3-block-1": "Footer text",
		"story-4-block-1": "Footnote text", "story-5-block-1": "Endnote text",
	}
	if !reflect.DeepEqual(seen, wantBlocks) {
		t.Fatalf("block IDs and text = %v", seen)
	}
	output := readFixture(t, filepath.Join(dir, name))
	for _, part := range []string{"word/header1.xml", "word/footer1.xml", "word/footnotes.xml", "word/endnotes.xml"} {
		if !strings.Contains(output[part], "Tr: ") {
			t.Fatalf("%s was not translated", part)
		}
	}
	for _, marker := range []string{`<w:b/>`, `<w:numId w:val="1"/>`, `<w:hyperlink r:id="link">`, `<w:tbl>`, `<a:srcRect l="5"/>`, `Tr: link &amp; label`} {
		if !strings.Contains(output["word/document.xml"], marker) {
			t.Errorf("document is missing %s", marker)
		}
	}
	var story story
	story.data, story.root = []byte(output["word/document.xml"]), "document"
	if err := story.parse(context.Background(), 1, false); err != nil || len(story.blocks) != 3 || story.blocks[0].Text != "Tr: Hello, world" {
		t.Fatalf("translated runs did not reassemble: %v, %v", story.blocks, err)
	}
	for _, part := range []string{"word/styles.xml", "word/_rels/document.xml.rels", "word/_rels/header1.xml.rels", "word/media/shared.png", "word/media/blank.png", "word/media/broken.png"} {
		if output[part] != parts[part] {
			t.Errorf("%s changed with image translation off", part)
		}
	}

	request.TranslateImages = true
	name, warnings, err = worker.process(context.Background(), input, dir, request, func(string) {})
	if err != nil || name != "example_2.docx" || !reflect.DeepEqual(warnings, []string{"embedded image OCR failed (1)", "embedded image was partially translated (1)"}) {
		t.Fatalf("enabled: name=%s warnings=%v error=%v", name, warnings, err)
	}
	if !reflect.DeepEqual(calls, []string{"no text", "bad image", "shared image"}) {
		t.Fatalf("OCR calls = %v", calls)
	}
	withImages := readFixture(t, filepath.Join(dir, name))
	for _, part := range []string{"word/media/blank.png", "word/media/broken.png", "word/media/unreferenced.png", "word/_rels/header1.xml.rels", "word/document.xml", "word/header1.xml"} {
		if withImages[part] != output[part] {
			t.Errorf("%s changed unexpectedly", part)
		}
	}
	if withImages["word/media/shared.png"] != "translated image" || readFixture(t, input)["word/media/shared.png"] != "shared image" {
		t.Fatal("the shared resource was not replaced only in the new document")
	}
}

func TestWordBatchMixedFilesContinuesAndProtectsNames(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "report.docx")
	doc := filepath.Join(dir, "report.doc")
	bad := filepath.Join(dir, "broken.docx")
	writeFixture(t, source, exampleParts())
	writeBytes(t, doc, "legacy")
	writeBytes(t, bad, "invalid ZIP")
	var cleaned bool
	service := &Service{outputRoot: filepath.Join(dir, "output"), processor: processor{
		text: translateBlocksFunc(prefixTranslation),
		convert: func(_ context.Context, _ *os.File) (*os.File, func(), error) {
			file, err := os.Open(source)
			return file, func() { _ = file.Close(); cleaned = true }, err
		},
	}}
	t.Cleanup(service.Close)
	selection, err := service.SelectFiles([]string{source, bad, doc})
	if err != nil {
		t.Fatal(err)
	}
	id, err := service.Start(context.Background(), Request{SelectionID: selection.ID, Source: "en", Target: "es", TranslateImages: true})
	if err != nil {
		t.Fatal(err)
	}
	status := waitForBatch(t, service, id)
	service.Close()
	if !cleaned || status.State != "completed_with_errors" || status.Processed != 3 {
		t.Fatalf("mixed batch = %+v, temporary output cleaned=%t", status, cleaned)
	}
	first, second, third := status.Files[0], status.Files[1], status.Files[2]
	if first.Output != "report.docx" || second.State != "failed" || second.Error == "" || third.Output == "" || strings.EqualFold(first.Output, third.Output) || len(first.Warnings) != 1 {
		t.Fatalf("mixed results = %+v", status.Files)
	}
	results, err := service.ResultsDirectory(id)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{first.Output, third.Output} {
		if _, err := os.Stat(filepath.Join(results, name)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWordBatchCancellationAndShutdown(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		t.Run(map[bool]string{true: "shutdown", false: "user cancel"}[shutdown], func(t *testing.T) {
			dir := t.TempDir()
			input := filepath.Join(dir, "blocked.docx")
			writeFixture(t, input, exampleParts())
			entered := make(chan struct{})
			service := &Service{outputRoot: filepath.Join(dir, "output"), processor: processor{
				text: translateBlocksFunc(func(ctx context.Context, _ []translation.TranslationBlock) ([]translation.TranslatedTextBlock, error) {
					close(entered)
					<-ctx.Done()
					return nil, ctx.Err()
				}),
			}}
			t.Cleanup(service.Close)
			selection, _ := service.SelectFiles([]string{input})
			id, err := service.Start(context.Background(), Request{SelectionID: selection.ID, Source: "en", Target: "es"})
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("translation did not start")
			}
			if shutdown {
				service.Close()
			} else {
				for i := 0; i < 2; i++ {
					if err := service.Cancel(id); err != nil {
						t.Fatal(err)
					}
				}
			}
			status := waitForBatch(t, service, id)
			if status.State != "cancelled" || status.Processed != 0 || status.Files[0].State != "cancelled" {
				t.Fatalf("cancelled batch = %+v", status)
			}
			if _, err := service.ResultsDirectory(id); err == nil {
				t.Fatal("cancelled document was published")
			}
			if entries, err := os.ReadDir(service.outputRoot); err != nil || len(entries) != 0 {
				t.Fatalf("leftover output: %v, %v", entries, err)
			}
		})
	}
}

func TestWordDocumentRejectsUnsafePackages(t *testing.T) {
	for _, test := range []struct {
		name, part, data, message string
	}{
		{"traversal", "../outside", "unsafe", "part name"},
		{"duplicate", "WORD/DOCUMENT.XML", "unsafe", "part name"},
		{"macro format", "[Content_Types].xml", typesXML("application/vnd.ms-word.document.macroEnabled.main+xml"), "macro-enabled"},
		{"DTD", "word/document.xml", `<!DOCTYPE w:document SYSTEM "https://invalid.example/entity"><w:document xmlns:w="` + wordNamespace + `"/>`, "directives"},
		{"external main", "_rels/.rels", relationshipsXML(relXML("main", "officeDocument", "https://invalid.example/remote", "External")), "main document relationship"},
		{"XML nesting", "word/document.xml", wordXML("document", strings.Repeat("<w:x>", maxXMLDepth)+strings.Repeat("</w:x>", maxXMLDepth)), "nesting"},
		{"oversized part", "word/media/oversized.bin", strings.Repeat("x", maxPartBytes+1), "size limit"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			input := filepath.Join(dir, "unsafe.docx")
			parts := exampleParts()
			parts[test.part] = test.data
			writeFixture(t, input, parts)
			worker := processor{text: translateBlocksFunc(func(context.Context, []translation.TranslationBlock) ([]translation.TranslatedTextBlock, error) {
				t.Fatal("unsafe document reached translation")
				return nil, errors.New("unexpected translation")
			})}
			_, _, err := worker.process(context.Background(), input, dir, Request{Source: "en", Target: "es"}, func(string) {})
			if err == nil || !strings.Contains(err.Error(), test.message) {
				t.Fatalf("rejection = %v", err)
			}
		})
	}
}

func TestWordDocumentFileSizeLimits(t *testing.T) {
	worker := processor{convert: func(context.Context, *os.File) (*os.File, func(), error) {
		return nil, nil, errors.New("converter reached")
	}}
	for _, test := range []struct {
		name, extension string
		size            int64
		wantError       string
	}{
		{"DOC at limit", ".doc", 64 << 20, "converter reached"},
		{"DOC over limit", ".doc", (64 << 20) + 1, "DOC exceeds the 64 MiB file limit"},
		{"DOCX at limit", ".docx", 128 << 20, "invalid DOCX archive or too many package parts"},
		{"DOCX over limit", ".docx", (128 << 20) + 1, "DOCX exceeds the 128 MiB file limit"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			input := filepath.Join(dir, "boundary"+test.extension)
			writeBytes(t, input, "")
			if err := os.Truncate(input, test.size); err != nil {
				t.Fatal(err)
			}

			// The empty contents fail validation only after passing the size check.
			_, _, err := worker.process(context.Background(), input, dir, Request{}, func(string) {})
			if err == nil || err.Error() != test.wantError {
				t.Fatalf("boundary error = %v, want %q", err, test.wantError)
			}
		})
	}
}

func TestMissingDOCConverterDoesNotPublish(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "legacy.doc")
	writeBytes(t, input, "invalid legacy document")
	worker := processor{convert: docConverter(dir, logger.Logger{})}
	_, _, err := worker.process(context.Background(), input, dir, Request{}, func(string) {})
	if err == nil || !strings.Contains(err.Error(), "doc2docx.exe") {
		t.Fatalf("missing converter error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "legacy.docx")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected result: %v", err)
	}
}

func TestWordBatchLogsOutputFailureWithoutDocumentData(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "private-document.docx")
	writeFixture(t, input, exampleParts())
	output := filepath.Join(dir, "protected-output")
	writeBytes(t, output, "occupied")
	var logs bytes.Buffer
	service := &Service{outputRoot: output, log: logger.Logger{Logger: slog.New(slog.NewTextHandler(&logs, nil))}}
	t.Cleanup(service.Close)
	selection, err := service.SelectFiles([]string{input})
	if err != nil {
		t.Fatal(err)
	}
	id, err := service.Start(context.Background(), Request{SelectionID: selection.ID, Source: "en", Target: "es"})
	if err != nil {
		t.Fatal(err)
	}
	status := waitForBatch(t, service, id)
	service.Close()
	if status.State != "completed_with_errors" || status.Files[0].Error == "" {
		t.Fatalf("save failure = %+v", status)
	}
	record := logs.String()
	if strings.Count(record, "output directory failed") != 1 ||
		!strings.Contains(record, "Word batch started") || !strings.Contains(record, "Word batch finished") ||
		strings.Contains(record, "private-document") || strings.Contains(record, "protected-output") || strings.Contains(record, "Hello, world") {
		t.Fatalf("unexpected diagnostic logging: %s", record)
	}
}

func waitForBatch(t *testing.T, service *Service, id string) Status {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		status, err := service.Status(id)
		if err != nil {
			t.Fatal(err)
		}
		if status.State != "processing" {
			return status
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("Word batch did not finish")
	return Status{}
}

func typesXML(main string) string {
	return `<Types xmlns="` + contentTypesNamespace + `"><Override PartName="/word/document.xml" ContentType="` + main + `"/></Types>`
}

func relationshipsXML(rels ...string) string {
	return `<Relationships xmlns="` + packageRelationships + `">` + strings.Join(rels, "") + `</Relationships>`
}

func relXML(id, kind, target, mode string) string {
	return `<Relationship Id="` + id + `" Type="` + officeRelationships + `/` + kind + `" Target="` + target + `" TargetMode="` + mode + `"/>`
}

func wordXML(root, contents string) string {
	return `<w:` + root + ` xmlns:w="` + wordNamespace + `" xmlns:r="` + officeRelationships + `" xmlns:a="` + drawingNamespace + `" xmlns:v="` + vmlNamespace + `" xmlns:o="` + officeVML + `">` + contents + `</w:` + root + `>`
}

func exampleParts() map[string]string {
	return map[string]string{
		"[Content_Types].xml": typesXML(mainDocumentType),
		"_rels/.rels":         relationshipsXML(relXML("main", "officeDocument", "/word/document.xml", "Internal")),
		"word/document.xml": wordXML("document", `<w:body><w:p><w:pPr><w:numPr><w:numId w:val="1"/></w:numPr></w:pPr>`+
			`<w:r><w:rPr><w:b/></w:rPr><w:t xml:space="default">Hello</w:t></w:r><w:r><w:t>, world</w:t></w:r>`+
			`<w:hyperlink r:id="link"><w:r><w:t>link &amp; label</w:t></w:r></w:hyperlink>`+
			`<w:r><w:drawing><a:blip r:embed="body-image"/><a:srcRect l="5"/></w:drawing></w:r></w:p>`+
			`<w:tbl><w:tr><w:tc><w:p><w:r><w:t>Cell text</w:t></w:r></w:p></w:tc></w:tr></w:tbl></w:body>`),
		"word/header1.xml": wordXML("hdr", `<w:p><w:r><w:t>Header text</w:t><w:pict>`+
			`<v:shape style="width:5pt;height:4pt"><v:imagedata r:id="same-image" cropleft="33f"/></v:shape>`+
			`<v:shape><v:imagedata o:relid="blank"/></v:shape><v:shape><v:imagedata r:id="failed"/></v:shape>`+
			`<v:shape><v:imagedata r:id="remote"/></v:shape></w:pict></w:r></w:p>`),
		"word/footer1.xml":   wordXML("ftr", `<w:p><w:r><w:t>Footer text</w:t></w:r></w:p>`),
		"word/footnotes.xml": wordXML("footnotes", `<w:footnote><w:p><w:r><w:t>Footnote text</w:t></w:r></w:p></w:footnote>`),
		"word/endnotes.xml":  wordXML("endnotes", `<w:endnote><w:p><w:r><w:t>Endnote text</w:t></w:r></w:p></w:endnote>`),
		"word/styles.xml":    wordXML("styles", `<w:style w:styleId="Heading"/>`),
		"word/_rels/document.xml.rels": relationshipsXML(
			relXML("h", "header", "header1.xml", "Internal"), relXML("f", "footer", "footer1.xml", "Internal"),
			relXML("fn", "footnotes", "footnotes.xml", "Internal"), relXML("en", "endnotes", "endnotes.xml", "Internal"),
			relXML("body-image", "image", "media/shared.png", "Internal"), relXML("link", "hyperlink", "https://invalid.example/link", "External")),
		"word/_rels/header1.xml.rels": relationshipsXML(
			relXML("same-image", "image", "/word/media/shared.png", "Internal"), relXML("blank", "image", "media/blank.png", "Internal"),
			relXML("failed", "image", "media/broken.png", "Internal"), relXML("remote", "image", "https://invalid.example/image.png", "External"),
			relXML("unused", "image", "media/unreferenced.png", "Internal")),
		"word/media/shared.png":       "shared image",
		"word/media/blank.png":        "no text",
		"word/media/broken.png":       "bad image",
		"word/media/unreferenced.png": "unreferenced",
	}
}

func writeFixture(t *testing.T, path string, parts map[string]string) {
	t.Helper()
	var data bytes.Buffer
	writer := zip.NewWriter(&data)
	for name, text := range parts {
		part, err := writer.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(part, text); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	writeBytes(t, path, data.String())
}

func writeBytes(t *testing.T, path, value string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFixture(t *testing.T, path string) map[string]string {
	t.Helper()
	reader, err := zip.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	parts := make(map[string]string, len(reader.File))
	for _, file := range reader.File {
		input, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(input)
		_ = input.Close()
		if err != nil {
			t.Fatal(err)
		}
		parts[file.Name] = string(data)
	}
	return parts
}
