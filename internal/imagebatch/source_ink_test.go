package imagebatch

import (
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/draw"
	"math"
	"reflect"
	"testing"

	"github.com/sympllate/translator/internal/ocr"
)

func TestPrepareChecksShortLabelAgainstFittedInk(t *testing.T) {
	directory := t.TempDir()
	writeTestFont(t, directory)
	renderer, err := NewRenderer(directory, DefaultRenderConfig(), &fakeInpaintEngine{})
	if err != nil {
		t.Fatal(err)
	}
	defer renderer.Close()

	for _, test := range []struct {
		name, translation string
		sourceSize        float64
		horizontalPad     int
		verticalPad       int
		decorate          func(*image.NRGBA, ocr.OCRBox)
		wantAdjusted      bool
		checkUnderfit     bool
		wantControlRow    bool
	}{
		{name: "inflated", translation: "Да.", wantAdjusted: true},
		{name: "short glyphs already fit", translation: "оо", horizontalPad: 5},
		{name: "refit would undershoot source ink", translation: "оо", sourceSize: 16, horizontalPad: 12, verticalPad: 11, checkUnderfit: true},
		{name: "multiline translation", translation: "Да\nНет"},
		{name: "clipped stroke", translation: "Да.", decorate: func(source *image.NRGBA, box ocr.OCRBox) {
			middle := box.Y + box.Height/2
			draw.Draw(source, image.Rect(box.X-2, middle-2, box.X+3, middle+3), image.Black, image.Point{}, draw.Src)
		}},
		{name: "compact button", translation: "Да.", decorate: func(source *image.NRGBA, box ocr.OCRBox) {
			border := image.Rect(box.X-5, box.Y+3, box.X+box.Width+5, box.Y+box.Height-3)
			draw.Draw(source, border, image.Black, image.Point{}, draw.Src)
			draw.Draw(source, border.Inset(1), image.NewUniform(source.NRGBAAt(0, 0)), image.Point{}, draw.Src)
		}},
		{name: "wide bordered button", translation: "Да.", wantControlRow: true, decorate: func(source *image.NRGBA, box ocr.OCRBox) {
			border := image.Rect(20, box.Y-3, 187, box.Y+box.Height+3)
			draw.Draw(source, border, image.Black, image.Point{}, draw.Src)
			draw.Draw(source, border.Inset(1), image.NewUniform(source.NRGBAAt(0, 0)), image.Point{}, draw.Src)
		}},
		{name: "radio mark outside OCR box", translation: "Да.", decorate: func(source *image.NRGBA, box ocr.OCRBox) {
			center := image.Pt(box.X-9, box.Y+box.Height/2)
			for y := -7; y <= 7; y++ {
				for x := -7; x <= 7; x++ {
					if distance := x*x + y*y; distance >= 32 && distance <= 49 {
						source.SetNRGBA(center.X+x, center.Y+y, color.NRGBA{A: 255})
					}
				}
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := solidNRGBA(240, 110, color.NRGBA{R: 250, G: 250, B: 250, A: 255})
			label := drawFixtureParagraph(t, renderer.fonts, source, "label", []string{"Yes"}, max(12, test.sourceSize), 90, 40, 0)
			horizontalPad := test.horizontalPad
			if horizontalPad == 0 {
				horizontalPad = 6
			}
			box := ExpandBox(label.Box, CleanupPadding{Horizontal: horizontalPad, Vertical: max(7, test.verticalPad)}, 240, 110)
			label.Box, label.Lines[0].Box, label.Lines[0].Words[0].Box = box, box, box
			if test.decorate != nil {
				test.decorate(source, box)
			}
			neighborY := 40
			if test.wantControlRow {
				neighborY = 72
			}
			neighbor := drawFixtureParagraph(t, renderer.fonts, source, "neighbor", []string{"Neighbor", "Second line"}, 12, 150, neighborY, 16)
			page := ocr.OCRPage{Image: ocr.OCRImageInfo{Width: 240, Height: 110}, Paragraphs: []ocr.OCRParagraph{label, neighbor}}
			translation := TranslationDocument{Blocks: []TranslatedBlock{
				{ID: "label", TranslatedText: test.translation},
				{ID: "neighbor", TranslatedText: "Соседняя\nстрока"},
			}}
			before, err := renderer.Prepare(t.Context(), source, page, translation)
			if err != nil {
				t.Fatal(err)
			}
			page.Diagnostics.Backend = "paddleocr"
			after, err := renderer.Prepare(t.Context(), source, page, translation)
			if err != nil {
				t.Fatal(err)
			}
			if len(before.Blocks) != 2 || len(after.Blocks) != 2 || after.Blocks[0].ID != label.ID || after.Blocks[1].ID != neighbor.ID {
				t.Fatalf("unexpected block set, skipped before=%+v after=%+v", before.SkippedBlocks, after.SkippedBlocks)
			}
			old, block := before.Blocks[0], after.Blocks[0]
			if test.wantControlRow && block.StructuralParentType != "control_row" {
				t.Fatalf("expected a bordered control row, got %s", block.StructuralParentType)
			}
			if !reflect.DeepEqual(before.Blocks[1].LineLayouts, after.Blocks[1].LineLayouts) ||
				before.Blocks[1].FontSize != after.Blocks[1].FontSize || !reflect.DeepEqual(old.Lines, block.Lines) {
				t.Fatal("correction changed neighbor placement or line breaks")
			}
			if !test.wantAdjusted {
				if test.checkUnderfit {
					size, ink, err := renderer.paddedShortLabelSize(source, newStructuralEdgeMap(source), label, before.Transform, old.PreferredFontSize, TextFitResult{FontSize: old.FontSize, Lines: old.Lines})
					if err != nil || size == 0 {
						t.Fatalf("expected a proposed refit, size=%g err=%v", size, err)
					}
					height, err := textInkHeight(renderer.fonts, old.Lines[0], size)
					if err != nil || height >= ink.Height-1 {
						t.Fatalf("refit fixture should undershoot source ink, height=%d source=%d err=%v", height, ink.Height, err)
					}
				}
				if block.FontEstimate.VisibleInkBox != nil || block.FontSize != old.FontSize {
					t.Fatalf("expected to keep size %g, got %g (%+v)", old.FontSize, block.FontSize, block.FontEstimate)
				}
				return
			}

			ink := block.FontEstimate.VisibleInkBox
			if ink == nil || block.FontEstimate.BeforeInkFontSize != old.PreferredFontSize ||
				block.FontEstimate.FontSize != block.PreferredFontSize || block.FontSize >= old.FontSize {
				t.Fatalf("expected correction of %g, got %g (%+v)", old.FontSize, block.FontSize, block.FontEstimate)
			}
			height, err := textInkHeight(renderer.fonts, block.Lines[0], block.FontSize)
			if err != nil {
				t.Fatal(err)
			}
			if height < ink.Height-1 || height > ink.Height+2 || block.FontSize <= float64(ink.Height) {
				t.Fatalf("ink height=%d source=%d font=%g", height, ink.Height, block.FontSize)
			}
			raw, err := json.Marshal(after)
			if err != nil {
				t.Fatal(err)
			}
			var debug RenderDocument
			if err := json.Unmarshal(raw, &debug); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(debug.Blocks[0].FontEstimate, block.FontEstimate) {
				t.Fatal("diagnostic JSON lost the font estimates")
			}
			var typography []BlockFateEvent
			for _, fate := range debug.BlockFates {
				if fate.ID != label.ID {
					continue
				}
				for _, event := range fate.Events {
					if event.Stage == "typography" {
						typography = append(typography, event)
					}
				}
			}
			want := BlockFateEvent{Stage: "typography", Decision: "adjusted", Reason: "padded_ocr_box", Strategy: "visible_ink_bounds"}
			if len(typography) != 1 || typography[0] != want {
				t.Fatalf("typography events for %s = %+v, want %+v", label.ID, typography, want)
			}
		})
	}
}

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
