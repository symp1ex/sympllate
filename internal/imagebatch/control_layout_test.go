package imagebatch

import (
	"context"
	"image"
	"image/color"
	"testing"

	"github.com/sympllate/translator/internal/ocr"
	"github.com/sympllate/translator/internal/translation"
)

func TestControlCleanupPreservesOriginalWhenBackgroundDiffers(t *testing.T) {
	source := solidNRGBA(90, 40, color.NRGBA{R: 228, G: 228, B: 228, A: 255})
	ink := image.Rect(25, 14, 60, 25)
	for y := ink.Min.Y; y < ink.Max.Y; y++ {
		for x := ink.Min.X; x < ink.Max.X; x += 3 {
			source.SetNRGBA(x, y, color.NRGBA{R: 185, G: 185, B: 185, A: 255})
		}
	}
	for _, tc := range []struct {
		name     string
		mismatch bool
	}{
		{"same surface", false},
		{"different surface", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raster := cloneNRGBA(source)
			if tc.mismatch {
				raster.SetNRGBA(ink.Max.X+1, ink.Min.Y, color.NRGBA{R: 70, G: 70, B: 70, A: 255})
			}
			renderer, err := NewRenderer(t.TempDir(), DefaultRenderConfig(), &fakeInpaintEngine{})
			if err != nil {
				t.Fatal(err)
			}
			defer renderer.Close()
			box := boxForRectangle(ink)
			document := RenderDocument{Blocks: []RenderBlock{{ID: "field", SourceBox: box, ControlCleanupBox: &box, CleanupSafe: true, CleanupMode: CleanupNeural}}}
			clean, filtered, _, err := renderer.Clean(context.Background(), raster, document)
			if err != nil {
				t.Fatal(err)
			}
			if tc.mismatch {
				if len(filtered.Blocks) != 0 || len(filtered.SkippedBlocks) != 1 || filtered.SkippedBlocks[0].Reason != "control_cleanup_background_mismatch" {
					t.Fatalf("cleanup outcome: %+v", filtered)
				}
				assertUnchangedPixels(t, raster, clean, raster.Bounds())
				return
			}
			if len(filtered.Blocks) != 1 {
				t.Fatalf("cleanup rejected: %+v", filtered.SkippedBlocks)
			}
			assertUnchangedPixels(t, source, clean, image.Rect(0, 0, 23, 40))
			if pixel := clean.NRGBAAt(ink.Min.X, ink.Min.Y); pixel.R != 228 {
				t.Fatalf("source stroke remains: %v", pixel)
			}
		})
	}
}

func TestAssembleControlTranslationUsesSourceLineIDs(t *testing.T) {
	lines := []ocr.OCRLine{{ID: "form-header", Text: "Size"}, {ID: "field-label", Text: "Paper size"}, {ID: "field-value", Text: "Letter"}}
	translations := map[string]translation.TranslatedTextBlock{
		"field-value": {Text: "Letter"}, "form-header": {Text: "Размер"}, "field-label": {Text: "Размер бумаги"},
	}
	block, ok := assembleControlTranslation("form", lines, translations)
	if !ok || block.Text != "Размер\nРазмер бумаги\nLetter" || len(block.Parts) != len(lines) || block.Parts[2].ID != lines[2].ID {
		t.Fatalf("mapped block: %+v, ok=%t", block, ok)
	}
	delete(translations, "field-label")
	if _, ok := assembleControlTranslation("form", lines, translations); ok {
		t.Fatal("accepted an incomplete mapping")
	}
}
