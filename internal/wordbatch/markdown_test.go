package wordbatch

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sympllate/translator/internal/logger"
	"github.com/sympllate/translator/internal/translation"
	"github.com/yuin/goldmark/ast"
	gfm "github.com/yuin/goldmark/extension/ast"
)

type markdownTestTranslator struct {
	translateBlocksFunc
	marked func(string) (string, error)
}

func (m markdownTestTranslator) TranslateUnsplitBlock(_ context.Context, _, _ string, block translation.TranslationBlock) (string, error) {
	return m.marked(block.Text)
}

func TestMarkdownPreservesSourceSyntaxAndTranslatesProse(t *testing.T) {
	lines := []string{
		"---", "secret: private-yaml", "title: Untouched", "---", "",
		"# Repeated heading", "", "## Repeated heading", "", "## Free heading", "",
		"## Fixed heading {#fixed-anchor}", "",
		"Outer **bold *nested* words** after ~~old words~~.", "",
		"> Quoted words  ", "> Next line", "", "- [x] Completed item", "- [ ] Open item", "",
		"| Column one | Column two |", "| :--- | ---: |", "| Cell contents | `keep \\| this` |", "",
		"[Direct label](https://example.test/a?q=42#place) and [Reference label][guide].",
		"[Shortcut] [Collapsed][] [Jump](#repeated-heading) [Second][repeat] [Fixed](#fixed-anchor)",
		"![Picture caption](../image.png?size=1#pixel) plus <https://example.test/auto#anchor> and ftp://example.test/path?q=5#part.", "",
		"[guide]: https://example.test/ref?q=x#frag \"reference title\"", "[Shortcut]: /shortcut", "[Collapsed]: /collapsed",
		"[repeat]: ./fixture.MD#repeated-heading-1", "",
		"Start `inline code` for {{ account.secret }} or {% if user %} with <em data-tag=\"html-private\">visible words</em>.",
		`Quoted words {{ "}}" | private_filter }}`,
		"Text <!-- inline-private --> after comment.", "", "<!--", "block-private", "-->", "",
		"<div data-x='literal'>", "Leave HTML block alone", "</div>", "",
		"~~~text", "Leave fenced code alone", "~~~", "", "    Leave indented code alone", "",
		"One last line", "",
	}
	var unmarked, marked []string
	replacements := strings.NewReplacer(
		"Free heading", "Titre libre", "Fixed heading", "Titre fixe", "Outer", "Avant", "bold", "fort", "nested", "imbriqué", "words", "mots", "after", "après", "old", "anciens",
		"Quoted", "Cités", "Next line", "Suite", "Completed item", "Terminé", "Open item", "Ouvert", "Column one", "Colonne une", "Column two", "Colonne deux",
		"Cell contents", "Gauche | droite", "Direct label", "Lien [direct]", "Reference label", "Référence", "Picture caption", "Légende", "One last line", "Dernière ligne",
	)
	worker := processor{
		text: markdownTestTranslator{
			translateBlocksFunc: translateBlocksFunc(func(_ context.Context, blocks []translation.TranslationBlock) ([]translation.TranslatedTextBlock, error) {
				var translated []translation.TranslatedTextBlock
				for _, block := range blocks {
					unmarked = append(unmarked, block.Text)
					translated = append(translated, translation.TranslatedTextBlock{ID: block.ID, Text: replacements.Replace(block.Text)})
				}
				return translated, nil
			}),
			marked: func(text string) (string, error) {
				marked = append(marked, text)
				return replacements.Replace(text), nil
			},
		},
		image: func(context.Context, []byte, string, string, string) ([]byte, string) {
			t.Fatal("image translation was invoked for Markdown")
			return nil, ""
		},
	}
	input := filepath.Join(t.TempDir(), "fixture.MD")
	original := utf8BOM + strings.Join(lines, "\r\n")
	writeBytes(t, input, original)
	directory := t.TempDir()
	name, warnings, err := worker.process(t.Context(), input, directory, Request{TranslateImages: true, TXTEncoding: "windows-1251"}, func(string) {})
	if err != nil || len(warnings) != 0 || name != "fixture.md" {
		t.Fatalf("Markdown process = %q, %v, %v", name, warnings, err)
	}
	assertTXTBytes(t, input, original)
	output := readTXTBytes(t, filepath.Join(directory, name))
	for _, want := range []string{
		utf8BOM + "---\r\nsecret: private-yaml\r\ntitle: Untouched\r\n---\r\n",
		"# Repeated heading\r\n", "## Repeated heading\r\n", "## Titre libre\r\n", "## Titre fixe {#fixed-anchor}\r\n",
		"Avant **fort *imbriqué* mots** après ~~anciens mots~~.", "> Cités mots  \r\n> Suite", "- [x] Terminé", "- [ ] Ouvert",
		"| Colonne une | Colonne deux |\r\n| :--- | ---: |\r\n| Gauche \\| droite | `keep \\| this` |",
		`[Lien \[direct\]](https://example.test/a?q=42#place)`, `[Référence][guide]`, `[Shortcut] [Collapsed][]`,
		`[guide]: https://example.test/ref?q=x#frag "reference title"`, `[repeat]: ./fixture.MD#repeated-heading-1`,
		`![Légende](../image.png?size=1#pixel)`, `<https://example.test/auto#anchor>`, `ftp://example.test/path?q=5#part.`,
		"`inline code`", "{{ account.secret }}", "{% if user %}", `<em data-tag="html-private">visible mots</em>`, "<!-- inline-private -->",
		`Cités mots {{ "}}" | private_filter }}`,
		"<!--\r\nblock-private\r\n-->", "<div data-x='literal'>\r\nLeave HTML block alone\r\n</div>",
		"~~~text\r\nLeave fenced code alone\r\n~~~", "    Leave indented code alone", "Dernière ligne\r\n",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("missing %q in:\n%s", want, output)
		}
	}
	if strings.Count(output, "\r\n") != strings.Count(original, "\r\n") || strings.Contains(strings.ReplaceAll(output, "\r\n", ""), "\n") {
		t.Fatal("newlines changed")
	}
	if !slices.ContainsFunc(marked, func(s string) bool { return strings.Contains(s, "Outer ⟦MD1⟧ bold ⟦MD2⟧ nested") }) {
		t.Fatalf("emphasis was not translated with context: %q", marked)
	}
	inputToModel := strings.Join(append(marked, unmarked...), "\n")
	for _, protected := range []string{"example.test", "image.png", "private", "account.secret", "if user", "inline code", "Leave", "Shortcut", "Collapsed", "Repeated heading", "keep"} {
		if strings.Contains(inputToModel, protected) {
			t.Errorf("protected data %q was sent to the model", protected)
		}
	}
	beforeLinks, beforeTree := markdownTestStructure(t, original)
	afterLinks, afterTree := markdownTestStructure(t, output)
	if !slices.Equal(beforeLinks, afterLinks) || !slices.Equal(beforeTree, afterTree) {
		t.Fatalf("links/tree before %v %v, after %v %v", beforeLinks, beforeTree, afterLinks, afterTree)
	}
}

func markdownTestStructure(t *testing.T, data string) (links, tree []string) {
	t.Helper()
	body := []byte(data)[markdownBodyStart([]byte(data)):]
	if err := ast.Walk(parseBatchMarkdown(body), func(node ast.Node, enter bool) (ast.WalkStatus, error) {
		if !enter {
			return ast.WalkContinue, nil
		}
		switch node := node.(type) {
		case *ast.Link:
			links = append(links, string(node.Destination))
		case *ast.Image:
			links = append(links, string(node.Destination))
		case *ast.AutoLink:
			links = append(links, string(node.URL(body)))
		case *ast.Emphasis:
			entry := node.Kind().String()
			for parent := node.Parent(); parent != nil; parent = parent.Parent() {
				entry = parent.Kind().String() + "/" + entry
			}
			tree = append(tree, entry)
		case *gfm.TableCell, *gfm.TableRow, *gfm.TableHeader, *gfm.TaskCheckBox:
			tree = append(tree, node.Kind().String())
		}
		return ast.WalkContinue, nil
	}); err != nil {
		t.Fatal(err)
	}
	return links, tree
}

func TestMarkdownMarkerFallbackAndUnsafeBlockIsolation(t *testing.T) {
	for _, test := range []struct {
		name  string
		model func(string) (string, error)
	}{
		{"missing", func(value string) (string, error) { return strings.ReplaceAll(value, "⟦MD1⟧", ""), nil }},
		{"corrupted", func(value string) (string, error) { return strings.ReplaceAll(value, "⟦MD1⟧", "⟦ MD1⟧"), nil }},
		{"duplicated", func(value string) (string, error) {
			return strings.ReplaceAll(value, "⟦MD1⟧", "⟦MD1⟧⟦MD1⟧"), nil
		}},
		{"oversize", func(string) (string, error) { return "", translation.ErrUnsplitBlockLimit }},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := filepath.Join(t.TempDir(), "fallback.md")
			writeBytes(t, input, "Before **inside** after\n\nBad **section** omitted\n\nUnsafe old\n\nSafe ending")
			worker := processor{text: markdownTestTranslator{
				marked: test.model,
				translateBlocksFunc: func(_ context.Context, inputs []translation.TranslationBlock) ([]translation.TranslatedTextBlock, error) {
					var results []translation.TranslatedTextBlock
					for _, input := range inputs {
						if strings.ContainsAny(input.Text, "⟦⟧") {
							t.Fatal("fallback sent a marker to the model")
						}
						if input.Text == "omitted" {
							continue
						}
						value := strings.ToUpper(input.Text)
						if input.Text == "Unsafe old" {
							value = "https://injected.test/url"
						}
						results = append(results, translation.TranslatedTextBlock{ID: input.ID, Text: value})
					}
					return results, nil
				},
			}}
			directory := t.TempDir()
			name, warnings, err := worker.process(t.Context(), input, directory, Request{}, func(string) {})
			if err != nil || len(warnings) != 1 || !strings.HasPrefix(warnings[0], "Kept 2 Markdown") {
				t.Fatalf("fallback = %q, %v, %v", name, warnings, err)
			}
			assertTXTBytes(t, filepath.Join(directory, name), "BEFORE **INSIDE** AFTER\n\nBad **section** omitted\n\nUnsafe old\n\nSAFE ENDING")
		})
	}
}

func TestMarkdownAnchorCollisionsAndAmbiguity(t *testing.T) {
	for _, test := range []struct{ input, want string }{
		{"# Other\n\n# Kept\n\n[Go](#kept)", "# Other\n\n# Kept\n\n[Aller](#kept)"},
		{"# Kept\n\n# Kept\n\n[Go](#kept-1)", "# Kept\n\n# Kept\n\n[Aller](#kept-1)"},
		{"# Other\n\n# Kept\n\n[Go](#legacy-id)", "# Other\n\n# Kept\n\n[Aller](#legacy-id)"},
		{"# Other\n\n<a id='explicit'></a>\n\n[Go](#explicit)", "# Kept\n\n<a id='explicit'></a>\n\n[Aller](#explicit)"},
		{"# Kept\n\nText <a href='#kept'>link</a>", "# Kept\n\nText <a href='#kept'>link</a>"},
		{"# Other\n\n[Go](other.md#other)", "# Kept\n\n[Aller](other.md#other)"},
	} {
		input := filepath.Join(t.TempDir(), "here.md")
		writeBytes(t, input, test.input)
		worker := processor{text: translateBlocksFunc(func(_ context.Context, blocks []translation.TranslationBlock) ([]translation.TranslatedTextBlock, error) {
			var results []translation.TranslatedTextBlock
			for _, block := range blocks {
				value := strings.NewReplacer("Other", "Kept", "Kept", "Traduit", "Go", "Aller").Replace(block.Text)
				results = append(results, translation.TranslatedTextBlock{ID: block.ID, Text: value})
			}
			return results, nil
		})}
		directory := t.TempDir()
		name, _, err := worker.process(t.Context(), input, directory, Request{}, func(string) {})
		if err != nil {
			t.Fatal(err)
		}
		assertTXTBytes(t, filepath.Join(directory, name), test.want)
	}
}

func TestMarkdownEmptyLimitsAndInvalidUTF8(t *testing.T) {
	for _, test := range []struct {
		name, content, errorText string
	}{
		{"empty", "", ""},
		{"BOM only", utf8BOM, ""},
		{"blank LF", "\n\n", ""},
		{"malformed UTF-8", "\xff\xfe", "expected UTF-8"},
		{"input limit", "", "input limit"},
		{"output limit", utf8BOM + "Prose", "output limit"},
	} {
		t.Run(test.name, func(t *testing.T) {
			input := filepath.Join(t.TempDir(), "fixture.md")
			writeBytes(t, input, test.content)
			if test.name == "input limit" {
				if err := os.Truncate(input, maxMarkdownInputBytes+1); err != nil {
					t.Fatal(err)
				}
			}
			worker := processor{text: translateBlocksFunc(func(_ context.Context, blocks []translation.TranslationBlock) ([]translation.TranslatedTextBlock, error) {
				if test.name != "output limit" {
					t.Fatal("unexpected translation")
				}
				return []translation.TranslatedTextBlock{{ID: blocks[0].ID, Text: strings.Repeat("a", maxMarkdownOutputBytes)}}, nil
			})}
			directory := t.TempDir()
			name, warnings, err := worker.process(t.Context(), input, directory, Request{}, func(string) {})
			if test.errorText != "" {
				if err == nil || !strings.Contains(err.Error(), test.errorText) {
					t.Fatalf("error = %v", err)
				}
				assertTXTEntries(t, directory, nil)
				return
			}
			if err != nil || len(warnings) != 0 || name != "fixture.md" {
				t.Fatalf("empty result = %q, %v, %v", name, warnings, err)
			}
			assertTXTBytes(t, filepath.Join(directory, name), test.content)
		})
	}
}

func TestMarkdownMixedBatchContinuesAndProtectsNames(t *testing.T) {
	dir := t.TempDir()
	first, second := filepath.Join(dir, "report.MD"), filepath.Join(t.TempDir(), "report.md")
	bad, txt := filepath.Join(dir, "bad.md"), filepath.Join(dir, "legacy.txt")
	doc, docx := filepath.Join(dir, "report.doc"), filepath.Join(dir, "report.docx")
	writeBytes(t, first, "# Markdown")
	writeBytes(t, second, utf8BOM+"Second file\n")
	writeBytes(t, bad, "\xff")
	writeBytes(t, txt, "\xcf\xf0\xe8\xe2\xe5\xf2")
	writeBytes(t, doc, "legacy document")
	writeFixture(t, docx, exampleParts())
	paths := []string{first, bad, txt, doc, docx, second}
	var originals []string
	for _, input := range paths {
		originals = append(originals, readTXTBytes(t, input))
	}
	service := &Service{outputRoot: filepath.Join(dir, "results"), processor: processor{
		text: translateBlocksFunc(prefixTranslation),
		convert: func(context.Context, *os.File) (*os.File, func(), error) {
			converted, err := os.Open(docx)
			return converted, func() { _ = converted.Close() }, err
		},
	}}
	id := startTXTTestBatch(t, service, paths, "windows-1251")
	status := waitForBatch(t, service, id)
	if status.State != "completed_with_errors" || status.Processed != len(paths) || status.Files[1].State != "failed" {
		t.Fatalf("mixed status = %+v", status)
	}
	for index, want := range []string{"report.md", "", "legacy.txt", "report.docx", "report_2.docx", "report_2.md"} {
		if status.Files[index].Output != want {
			t.Fatalf("file %d output = %q, want %q", index, status.Files[index].Output, want)
		}
		assertTXTBytes(t, paths[index], originals[index])
	}
	results, err := service.ResultsDirectory(id)
	if err != nil {
		t.Fatal(err)
	}
	assertTXTBytes(t, filepath.Join(results, "report.md"), "# Tr: Markdown")
	assertTXTBytes(t, filepath.Join(results, "report_2.md"), utf8BOM+"Tr: Second file\n")
	assertTXTBytes(t, filepath.Join(results, "legacy.txt"), "Tr: \xcf\xf0\xe8\xe2\xe5\xf2")
	assertTXTEntries(t, results, []string{"legacy.txt", "report.docx", "report.md", "report_2.docx", "report_2.md"})
}

func TestMarkdownCancellationKeepsPublishedFiles(t *testing.T) {
	dir := t.TempDir()
	first, second := filepath.Join(dir, "first.md"), filepath.Join(dir, "second.md")
	writeBytes(t, first, "")
	writeBytes(t, second, "Block this translation")
	entered := make(chan struct{})
	var logs bytes.Buffer
	service := &Service{outputRoot: filepath.Join(dir, "output"), log: logger.Logger{Logger: slog.New(slog.NewTextHandler(&logs, nil))},
		processor: processor{text: translateBlocksFunc(func(ctx context.Context, _ []translation.TranslationBlock) ([]translation.TranslatedTextBlock, error) {
			close(entered)
			<-ctx.Done()
			return nil, ctx.Err()
		})},
	}
	id := startTXTTestBatch(t, service, []string{first, second}, "ignored-for-markdown")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("second file did not reach the provider")
	}
	if err := service.Cancel(id); err != nil {
		t.Fatal(err)
	}
	status := waitForBatch(t, service, id)
	service.Close()
	if status.State != "cancelled" || status.Processed != 1 || status.Files[1].State != "cancelled" || strings.Count(logs.String(), "state=cancelled") != 1 {
		t.Fatalf("cancelled status = %+v, logs = %s", status, &logs)
	}
	results, err := service.ResultsDirectory(id)
	if err != nil {
		t.Fatal(err)
	}
	assertTXTEntries(t, results, []string{"first.md"})
}

func TestMarkdownLogsSanitizedFailuresAndWarnings(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "private-missing.md")
	invalid, fails, warning := filepath.Join(dir, "private-parse.md"), filepath.Join(dir, "private-model.md"), filepath.Join(dir, "private-warning.md")
	writeBytes(t, invalid, "\xff private")
	writeBytes(t, fails, "---\nkey: private-yaml\n---\nReject this source https://example.test/?private#tag")
	writeBytes(t, warning, "Keep this original content")
	var logs bytes.Buffer
	service := &Service{outputRoot: filepath.Join(dir, "output"), log: logger.Logger{Logger: slog.New(slog.NewTextHandler(&logs, nil))},
		processor: processor{text: translateBlocksFunc(func(_ context.Context, blocks []translation.TranslationBlock) ([]translation.TranslatedTextBlock, error) {
			if strings.HasPrefix(blocks[0].Text, "Reject") {
				return nil, errors.New("private-model-response https://example.test/?private#tag")
			}
			return nil, nil
		})},
	}
	id := startTXTTestBatch(t, service, []string{missing, invalid, fails, warning}, "")
	status := waitForBatch(t, service, id)
	service.Close()
	if status.State != "completed_with_errors" || len(status.Files[3].Warnings) != 1 || status.Files[3].Output == "" {
		t.Fatalf("status = %+v", status)
	}
	for _, expected := range []string{"Word batch started", "Word batch finished", "cannot open the selected file", "cannot parse Markdown", "could not translate the Markdown", "Markdown warnings"} {
		if strings.Count(logs.String(), expected) != 1 {
			t.Errorf("expected one %q event in:\n%s", expected, &logs)
		}
	}
	for _, secret := range []string{"private", "example.test", "Reject this source", "Keep this original content"} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("logs contain %q", secret)
		}
	}
	directory := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, _, err := service.processor.process(ctx, warning, directory, Request{}, func(stage string) {
		if stage == "save" {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel at save = %v", err)
	}
	assertTXTEntries(t, directory, nil)
}
