package wordbatch

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/sympllate/translator/internal/config"
	"github.com/sympllate/translator/internal/logger"
	"github.com/sympllate/translator/internal/ollama"
	"golang.org/x/text/encoding/unicode"
)

func TestOllamaFileBatchPreservesDocumentFormats(t *testing.T) {
	cfg := config.Default()
	cfg.Ollama.NumCtx, cfg.Ollama.NumPredict = 2048, 1024
	var mu sync.Mutex
	var sources []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Prompt  string `json:"prompt"`
			Options struct {
				NumCtx     int `json:"num_ctx"`
				NumPredict int `json:"num_predict"`
			} `json:"options"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Errorf("decode request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/api/generate" ||
			request.Options.NumCtx != 2048 || request.Options.NumPredict != 1024 {
			t.Errorf("unexpected Ollama endpoint or options: %s %s %+v", r.Method, r.URL.Path, request.Options)
		}
		_, encoded, found := strings.Cut(request.Prompt, "Source text (JSON string):\n")
		var source string
		if !found || json.Unmarshal([]byte(encoded), &source) != nil || len(encoded) > 638 {
			t.Error("expected a text translation request within the portable token budget")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		sources = append(sources, source)
		mu.Unlock()
		response := strings.ToUpper(source)
		reason := "stop"
		switch source {
		case "Broken ⟦MD1⟧ marker":
			response = "BROKEN MARKER"
		case "Short ⟦MD1⟧ response":
			response, reason = "SHORT", "length"
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"response": response, "done_reason": reason})
	}))
	defer server.Close()
	cfg.Ollama.BaseURL = server.URL
	client, err := ollama.New(cfg.Ollama, cfg.Limits.MaxInputCharacters)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	service, err := NewService(dir, client, cfg.Limits.MaxInputCharacters, nil, logger.Logger{})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()

	docx := filepath.Join(dir, "sample.docx")
	parts := exampleParts()
	longParagraph := strings.Repeat("chapter text ", 60) + "ending"
	parts["word/document.xml"] = strings.Replace(parts["word/document.xml"], "</w:body>",
		"<w:p><w:r><w:t>"+longParagraph+"</w:t></w:r></w:p></w:body>", 1)
	writeFixture(t, docx, parts)

	md := filepath.Join(dir, "sample.md")
	const link = "https://example.test/path?a=b#part"
	longLabel := strings.Repeat("alpha ", 104) + "alpha"
	markdown := "Read **this** [guide](" + link + ").\n\n" +
		longLabel + " **appendix**\n\nBroken *marker*\n\nShort *response*\n\n`unchanged code`\n"
	writeBytes(t, md, markdown)

	txt := filepath.Join(dir, "sample.txt")
	longLine := strings.Repeat("long line ", 80) + "ending"
	txtSource := "\t" + longLine + "  \r\n\r\n Visit " + link + " now\n"
	encodeTXT := func(value string) string {
		t.Helper()
		encoded, err := unicode.UTF16(unicode.LittleEndian, unicode.UseBOM).NewEncoder().String(value)
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}
	writeBytes(t, txt, encodeTXT(txtSource))

	selection, err := service.SelectFiles([]string{docx, md, txt})
	if err != nil {
		t.Fatal(err)
	}
	id, err := service.Start(t.Context(), Request{SelectionID: selection.ID, Source: "en", Target: "ru"})
	if err != nil {
		t.Fatal(err)
	}
	status := waitForBatch(t, service, id)
	if status.State != "completed" || status.Processed != 3 {
		t.Fatalf("batch = %+v", status)
	}
	results, err := service.ResultsDirectory(id)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range status.Files {
		if file.State != "completed" || file.Output != file.Name || len(file.Warnings) != 0 {
			t.Fatalf("batch file = %+v", file)
		}
	}

	outputDOCX := readFixture(t, filepath.Join(results, "sample.docx"))
	var translatedStory story
	translatedStory.data, translatedStory.root = []byte(outputDOCX["word/document.xml"]), "document"
	if err := translatedStory.parse(t.Context(), 1, false); err != nil {
		t.Fatal(err)
	}
	var translatedBlocks []string
	for _, block := range translatedStory.blocks {
		translatedBlocks = append(translatedBlocks, block.Text)
	}
	if want := []string{"HELLO, WORLD", "LINK & LABEL", "CELL TEXT", strings.ToUpper(longParagraph)}; !slices.Equal(translatedBlocks, want) {
		t.Fatalf("DOCX text blocks = %q, want %q", translatedBlocks, want)
	}
	for _, markup := range []string{`<w:b/>`, `<w:numId w:val="1"/>`, `<w:hyperlink r:id="link">`, "<w:tbl>", `<a:srcRect l="5"/>`} {
		if !strings.Contains(outputDOCX["word/document.xml"], markup) {
			t.Errorf("DOCX lost %s", markup)
		}
	}
	for _, part := range []string{"word/_rels/document.xml.rels", "word/styles.xml", "word/media/shared.png"} {
		if outputDOCX[part] != parts[part] {
			t.Errorf("DOCX part %s changed", part)
		}
	}
	if !strings.Contains(outputDOCX["word/header1.xml"], "HEADER TEXT") || !reflect.DeepEqual(readFixture(t, docx), parts) {
		t.Error("DOCX header was not translated or the original changed")
	}

	gotMarkdown, err := os.ReadFile(filepath.Join(results, "sample.md"))
	if err != nil {
		t.Fatal(err)
	}
	wantMarkdown := "READ **THIS** [GUIDE](" + link + ").\n\n" +
		strings.ToUpper(longLabel) + " **APPENDIX**\n\nBROKEN *MARKER*\n\nSHORT *RESPONSE*\n\n`unchanged code`\n"
	if string(gotMarkdown) != wantMarkdown {
		t.Fatalf("Markdown = %q, want %q", gotMarkdown, wantMarkdown)
	}
	assertTXTBytes(t, filepath.Join(results, "sample.txt"),
		encodeTXT("\t"+strings.ToUpper(longLine)+"  \r\n\r\n VISIT "+link+" NOW\n"))
	assertTXTBytes(t, txt, encodeTXT(txtSource))

	mu.Lock()
	defer mu.Unlock()
	var marked []string
	for _, source := range sources {
		if strings.Contains(source, "⟦MD") {
			marked = append(marked, source)
		}
	}
	if want := []string{"Read ⟦MD1⟧ this ⟦MD2⟧ guide", "Broken ⟦MD1⟧ marker", "Short ⟦MD1⟧ response"}; !slices.Equal(marked, want) {
		t.Errorf("marked Markdown requests = %q, want %q", marked, want)
	}
	for _, source := range []string{longLabel, "appendix", "Broken", "marker", "Short", "response", "Visit", "now"} {
		if !slices.Contains(sources, source) {
			t.Errorf("missing fragment request for %q", source)
		}
	}
	for _, source := range []string{"Read", "this", "guide", longParagraph, longLine} {
		if slices.Contains(sources, source) {
			t.Errorf("unexpected fragment or over-budget request for %q", source)
		}
	}
}
