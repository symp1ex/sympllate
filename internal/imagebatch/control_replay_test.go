package imagebatch

import (
	"context"
	"encoding/json"
	"image"
	"image/draw"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/sympllate/translator/internal/ocr"
)

func TestPortableControlReplay(t *testing.T) {
	root := os.Getenv("SYMPLLATE_CONTROL_REPLAY")
	if root == "" {
		t.Skip("set SYMPLLATE_CONTROL_REPLAY to the saved TAX and Service run")
	}
	root, err := filepath.Abs(root)
	if err != nil {
		t.Fatal(err)
	}
	renderer, err := NewRenderer(filepath.Dir(filepath.Dir(root)), DefaultRenderConfig(), &fakeInpaintEngine{})
	if err != nil {
		t.Fatal(err)
	}
	defer renderer.Close()
	for _, stem := range []string{"TAX and Service-1", "TAX and Service-2", "TAX and Service-3"} {
		var page ocr.OCRPage
		var translation TranslationDocument
		for path, dst := range map[string]any{filepath.Join("ocr", stem+".ocr.json"): &page, filepath.Join("translations", stem+".translation.json"): &translation} {
			raw, err := os.ReadFile(filepath.Join(root, path))
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, dst); err != nil {
				t.Fatal(err)
			}
		}
		f, err := os.Open(filepath.Join(root, "images", stem+".png"))
		if err != nil {
			t.Fatal(err)
		}
		source, err := png.Decode(f)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		raster := image.NewNRGBA(source.Bounds())
		draw.Draw(raster, raster.Bounds(), source, source.Bounds().Min, draw.Src)
		doc, err := renderer.Prepare(ctx, raster, page, translation)
		if err != nil {
			t.Fatal(err)
		}
		find := func(id string) RenderBlock {
			for _, block := range doc.Blocks {
				if block.ID == "p1-b"+id+"-par1" {
					return block
				}
			}
			return RenderBlock{}
		}
		check := func(name, id string, valid func(RenderBlock) bool) {
			t.Run(name, func(t *testing.T) {
				block := find(id)
				if !valid(block) {
					t.Errorf("font=%g bounds=%+v lines=%+v fallback=%s id=%s", block.FontSize, block.TextBox, block.LineLayouts, block.FallbackReason, block.ID)
				}
			})
		}
		single := func(area image.Rectangle) func(RenderBlock) bool {
			return func(block RenderBlock) bool {
				if len(block.LineLayouts) != 1 {
					return false
				}
				line := block.LineLayouts[0]
				return image.Pt(line.X, line.BaselineY).In(area) && line.X+line.Width <= area.Max.X
			}
		}
		switch stem {
		case "TAX and Service-1":
			check("checkbox", "58", single(image.Rect(1080, 862, 1148, 882)))
			check("tax_group", "65", func(block RenderBlock) bool {
				return len(block.LineLayouts) == 3 && block.LineLayouts[1].BaselineY < 1342 && block.LineLayouts[2].BaselineY < 1360
			})
		case "TAX and Service-2":
			check("button", "44", single(image.Rect(818, 905, 909, 936)))
			check("icon", "31", func(block RenderBlock) bool { return block.ID == "" })
		case "TAX and Service-3":
			check("start_cell", "15", single(image.Rect(164, 734, 225, 760)))
			check("fragment_apply", "13", func(block RenderBlock) bool { return block.ID == "" })
			check("fragment_places", "39", func(block RenderBlock) bool { return block.ID == "" })
			check("numeric_field", "25", single(image.Rect(520, 605, 589, 626)))
			check("type_heading", "49", single(image.Rect(604, 1319, 662, 1340)))
			check("discount_radio", "50", single(image.Rect(624, 1345, 735, 1364)))
			check("surcharge_radio", "51", single(image.Rect(624, 1368, 735, 1390)))
			check("percentage_radio", "55", single(image.Rect(754, 1345, 888, 1366)))
			check("fixed_radio", "56", single(image.Rect(754, 1368, 892, 1390)))
		}
		clean, filtered, stats, err := renderer.Clean(ctx, raster, doc)
		if err != nil {
			t.Fatal(err)
		}
		switch stem {
		case "TAX and Service-1":
			assertUnchangedPixels(t, raster, clean, image.Rect(1065, 862, 1079, 876))
		case "TAX and Service-2":
			assertUnchangedPixels(t, raster, clean, image.Rect(517, 537, 528, 546))
		case "TAX and Service-3":
			for _, id := range []string{"14", "15", "18", "25"} {
				t.Run("cleanup_"+id, func(t *testing.T) {
					for _, fate := range filtered.BlockFates {
						if fate.ID != "p1-b"+id+"-par1" {
							continue
						}
						for _, event := range fate.Events {
							if event.Strategy == "verified_control_background" {
								return
							}
						}
						t.Fatalf("fate=%+v", fate)
					}
					t.Fatal("missing block fate")
				})
			}
			for _, rect := range []image.Rectangle{
				image.Rect(607, 1346, 624, 1362), image.Rect(607, 1370, 624, 1386),
				image.Rect(737, 1346, 754, 1362), image.Rect(737, 1370, 754, 1386),
			} {
				assertUnchangedPixels(t, raster, clean, rect)
			}
			for _, id := range []string{"41", "42", "47", "57"} {
				block := find(id)
				if block.FontEstimate.VisibleInkBox == nil || block.ControlCleanupBox != nil {
					t.Errorf("existing ink correction for %s changed: %+v", block.SourceText, block.FontEstimate)
				}
			}
		}
		if stats.Diagnostics.FinalCleanupMask == nil {
			t.Fatal("missing cleanup mask")
		}
	}
}

func assertUnchangedPixels(t *testing.T, source, clean *image.NRGBA, rect image.Rectangle) {
	t.Helper()
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		for x := rect.Min.X; x < rect.Max.X; x++ {
			if source.NRGBAAt(x, y) != clean.NRGBAAt(x, y) {
				t.Fatalf("graphic pixel %d,%d changed in %v", x, y, rect)
			}
		}
	}
}
