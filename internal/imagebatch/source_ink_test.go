package imagebatch

import (
	"context"
	"image"
	"image/color"
	"image/draw"
	"math"
	"testing"

	"github.com/sympllate/translator/internal/ocr"
)

func TestPrepareCorrectsInflatedShortLabelTypography(t *testing.T) {
	directory := t.TempDir()
	writeTestFont(t, directory)
	config := DefaultRenderConfig()
	renderer, err := NewRenderer(directory, config, &fakeInpaintEngine{})
	if err != nil {
		t.Fatal(err)
	}
	defer renderer.Close()

	for _, test := range []struct {
		name       string
		size       float64
		pad        int
		decoration string
		wantReason string
	}{
		{name: "small label beside graphic", size: 12, pad: 20, decoration: "graphic", wantReason: "padded_ocr_box"},
		{name: "genuinely large label", size: 30, pad: 5},
		{name: "ambiguous neighboring label", size: 12, pad: 20, decoration: "second label", wantReason: "ambiguous_visible_ink"},
		{name: "clipped field border", size: 12, pad: 20, decoration: "field", wantReason: "clipped_ink_container"},
		{name: "faint strokes", size: 12, pad: 20, decoration: "low contrast"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			source := solidNRGBA(230, 110, color.NRGBA{R: 250, G: 250, B: 250, A: 255})
			paragraph := drawFixtureParagraph(t, renderer.fonts, source, "label", []string{"Tax"}, test.size, 90, 40, 0)
			ink := paragraph.Box
			box := ExpandBox(ink, CleanupPadding{Horizontal: test.pad, Vertical: test.pad}, 230, 110)
			switch test.decoration {
			case "second label":
				drawFixtureParagraph(t, renderer.fonts, source, "neighbor", []string{"Tax"}, test.size, 90, 51, 0)
			case "graphic":
				draw.Draw(source, image.Rect(71, 37, 83, 51), image.Black, image.Point{}, draw.Src)
			case "field":
				border := image.Rect(84, 34, box.X+box.Width+4, 55)
				draw.Draw(source, border, image.Black, image.Point{}, draw.Src)
				draw.Draw(source, border.Inset(1), image.NewUniform(source.NRGBAAt(0, 0)), image.Point{}, draw.Src)
				drawFixtureParagraph(t, renderer.fonts, source, "label", []string{"Tax"}, test.size, 90, 40, 0)
			case "low contrast":
				fade := image.NewUniform(color.NRGBA{R: 255, G: 255, B: 255, A: 180})
				draw.Draw(source, source.Bounds(), fade, image.Point{}, draw.Over)
			}
			paragraph.Box, paragraph.Lines[0].Box, paragraph.Lines[0].Words[0].Box = box, box, box
			page := ocr.OCRPage{Image: ocr.OCRImageInfo{Width: 230, Height: 110}, Diagnostics: ocr.OCRDiagnostics{Backend: "paddleocr"}, Paragraphs: []ocr.OCRParagraph{paragraph}}
			translation := TranslationDocument{Blocks: []TranslatedBlock{{ID: "label", TranslatedText: "Fee", Status: "translated"}}}
			document, err := renderer.Prepare(ctx, source, page, translation)
			if err != nil {
				t.Fatal(err)
			}
			if len(document.Blocks) != 1 {
				t.Fatalf("expected a renderable label: %+v", document.SkippedBlocks)
			}
			block := document.Blocks[0]
			if block.SourceBox != box || len(block.CleanupRegions) != 1 || block.CleanupRegions[0].Box != box {
				t.Fatalf("source and cleanup geometry must retain the OCR box: %+v", block)
			}
			previous, err := EstimateSourceFontSize(ctx, renderer.fonts, paragraph, document.Transform, config.MinimumFontSize, config.MaximumFontSize)
			if err != nil {
				t.Fatal(err)
			}
			if test.wantReason == "padded_ocr_box" {
				if previous < 2*test.size || math.Abs(block.PreferredFontSize-test.size) > 2 {
					t.Fatalf("expected pixel estimate near %.1f for padded box (geometry estimate %.2f), got %.2f", test.size, previous, block.PreferredFontSize)
				}
				if block.FontEstimate.VisibleInkBox == nil || block.FontEstimate.BeforeInkFontSize != previous {
					t.Fatalf("missing pixel measurement diagnostics: %+v", block.FontEstimate)
				}
			} else if block.PreferredFontSize != previous || block.FontEstimate.VisibleInkBox != nil {
				t.Fatalf("expected to retain the geometry estimate %.2f, got %.2f", previous, block.PreferredFontSize)
			}
			var reason string
			for _, event := range document.BlockFates[0].Events {
				if event.Stage == "typography" {
					reason = event.Reason
				}
			}
			if reason != test.wantReason {
				t.Fatalf("typography reason = %q, want %q", reason, test.wantReason)
			}
		})
	}
}
