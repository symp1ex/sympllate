package wordbatch

import (
	"bytes"
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sympllate/translator/internal/translation"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
)

func TestMarkdownInlineBoundaries(t *testing.T) {
	for _, tt := range []struct {
		name, input, marked, want, html string
		fallback, warning               bool
	}{
		{"heading", "#### Block parser (`parser.BlockParser`)\n", "Analyseur", "#### Analyseur (`parser.BlockParser`)\n", "Analyseur (<code>parser.BlockParser</code>)", false, false},
		{"table", "| Header |\n| --- |\n| Start with `www.`. Next sentence |\n", "Début ⟦MD1⟧ Suite", "| HEADER |\n| --- |\n| Début `www.`. Suite |\n", "Début <code>www.</code>. Suite", false, false},
		{"comma", "Choose `A`, and `B`\n", "Choisir ⟦MD1⟧ puis", "Choisir `A`, puis `B`\n", "Choisir <code>A</code>, puis <code>B</code>", false, false},
		{"literal ticks on code", "Call `n.Init(n)` in constructor.\n", "Appeler ` ⟦MD1⟧ ` au constructeur.", "CALL `n.Init(n)` IN CONSTRUCTOR.\n", "CALL <code>n.Init(n)</code> IN CONSTRUCTOR.", true, false},
		{"literal ticks on link", "Use [LineBreakStrategy](/docs) here.\n", "Utiliser ` ⟦MD1⟧ LineBreakStrategy ⟦MD2⟧ ` ici.", "USE [LINEBREAKSTRATEGY](/docs) HERE.\n", `USE <a href="/docs">LINEBREAKSTRATEGY</a> HERE.`, true, false},
		{"new autolink on reparse", "Use [Label](/target) here.\n", "Visit https://example.test ⟦MD1⟧ Label ⟦MD2⟧ here.", "USE [LABEL](/target) HERE.\n", `USE <a href="/target">LABEL</a> HERE.`, true, false},
		{"external closing parenthesis", "Inspect (see [Parse options](/options)).\n", "Examiner ⟦MD1⟧ voir ⟦MD2⟧ Options)", "INSPECT (SEE [PARSE OPTIONS](/options)).\n", `INSPECT (SEE <a href="/options">PARSE OPTIONS</a>).`, true, false},
		{"nested reference", "See (**[`` `item` `` *details*][ref]**).\r\n\r\n[ref]: /dest \"title\"\r\n", "Voir ⟦MD1⟧ détails )", "SEE (**[`` `item` `` *DETAILS*][ref]**).\r\n\r\n[ref]: /dest \"title\"\r\n", `<strong><a href="/dest" title="title"><code>` + "`item`" + `</code> <em>DETAILS</em></a></strong>).`, true, false},
		{"parentheses across emphasis", "Before (use **this `code`**).\n", "Avant ⟦MD1⟧ utiliser ⟦MD2⟧ ceci", "Avant (utiliser **ceci `code`**).\n", "Avant (utiliser <strong>ceci <code>code</code></strong>).", false, false},
		{"stray comma after link", "See ([Guide](/x)) *First available*.\n", "Voir ⟦MD1⟧ guide ⟦MD2⟧ , disponible", "SEE ([GUIDE](/x)) *FIRST AVAILABLE*.\n", `SEE (<a href="/x">GUIDE</a>) <em>FIRST AVAILABLE</em>.`, true, false},
		{"stray comma inside label", "See ([Guide](/x)) *First available*.\n", "Voir ⟦MD1⟧ , guide ⟦MD2⟧ disponible", "SEE ([GUIDE](/x)) *FIRST AVAILABLE*.\n", `SEE (<a href="/x">GUIDE</a>) <em>FIRST AVAILABLE</em>.`, true, false},
		{"escaped source", "Before \\(`code`\\). After\n", "Avant ⟦MD1⟧ Après", "Avant \\(`code`\\). Après\n", "Avant (<code>code</code>). Après", false, false},
		{"escaped ticks at line edges", "\\``code`\\`, then **[Label][ref]**\n\n[ref]: /dest\n", "Puis ⟦MD1⟧ Le lien", "\\``code`\\`, Puis **[Le lien][ref]**\n\n[ref]: /dest\n", "`<code>code</code>`, Puis <strong><a href=\"/dest\">Le lien</a></strong>", false, false},
		{"bad fallback", "Call `code` from broken.\n", "Appeler ` ⟦MD1⟧ depuis.", "Call `code` from broken.\n", "Call <code>code</code> from broken.", true, true},
		{"unrelated prose punctuation", "First, say (something): then use `code` here.\n", "D'abord dire ceci, utiliser ⟦MD1⟧ ici !", "D'abord dire ceci, utiliser `code` ici !\n", "D'abord dire ceci, utiliser <code>code</code> ici !", false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var marked []string
			var fragments []string
			worker := processor{text: markdownTestTranslator{
				marked: func(prompt string) (string, error) {
					marked = append(marked, prompt)
					if tt.name == "external closing parenthesis" && strings.Contains(prompt, "Inspect (see") {
						return "Examiner (voir ⟦MD1⟧ Options)", nil
					}
					if tt.name == "parentheses across emphasis" && strings.Contains(prompt, "Before (use") {
						return "Avant utiliser ⟦MD1⟧ ceci", nil
					}
					return tt.marked, nil
				},
				translateBlocksFunc: func(_ context.Context, blocks []translation.TranslationBlock) ([]translation.TranslatedTextBlock, error) {
					var results []translation.TranslatedTextBlock
					for _, b := range blocks {
						fragments = append(fragments, b.Text)
						value := strings.ToUpper(b.Text)
						if tt.name == "heading" {
							value = tt.marked
						}
						if tt.warning && strings.HasPrefix(b.Text, "from") {
							value = "` DEPUIS"
						}
						results = append(results, translation.TranslatedTextBlock{ID: b.ID, Text: value})
					}
					return results, nil
				},
			}}
			input, dir := filepath.Join(t.TempDir(), "example.md"), t.TempDir()
			writeBytes(t, input, tt.input)
			name, warnings, err := worker.process(t.Context(), input, dir, Request{}, func(string) {})
			if err != nil || (len(warnings) > 0) != tt.warning {
				t.Fatalf("published %q, warnings %v, err %v; marked %q, fragments %q", name, warnings, err, marked, fragments)
			}
			output := readTXTBytes(t, filepath.Join(dir, name))
			if output != tt.want {
				t.Fatalf("output %q, want %q; marked %q, fragments %q", output, tt.want, marked, fragments)
			}
			if tt.fallback && (len(marked) != 1 || len(fragments) < 2) {
				t.Fatalf("expected marked attempt and fallback, got %q and %q", marked, fragments)
			}
			links, tree := markdownTestStructure(t, tt.input)
			gotLinks, gotTree := markdownTestStructure(t, output)
			if !slices.Equal(links, gotLinks) || !slices.Equal(tree, gotTree) {
				t.Fatal("targets or nesting changed")
			}
			var rendered bytes.Buffer
			if err := goldmark.New(goldmark.WithExtensions(extension.GFM)).Convert([]byte(output), &rendered); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(rendered.String(), tt.html) {
				t.Fatalf("HTML %q missing %q", rendered.String(), tt.html)
			}
		})
	}
}
