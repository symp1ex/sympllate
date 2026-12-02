package ocr

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"testing"
	"time"

	"github.com/sympllate/translator/internal/translation"
)

func TestPaddleRetriesFragmentBeforeGrouping(t *testing.T) {
	source := image.NewNRGBA(image.Rect(0, 0, 250, 70))
	draw.Draw(source, source.Bounds(), image.White, image.Point{}, draw.Src)
	for x := 23; x < 200; x += 8 {
		draw.Draw(source, image.Rect(x, 25, x+4, 35), image.Black, image.Point{}, draw.Src)
	}
	draw.Draw(source, image.Rect(25, 52, 34, 57), image.NewUniform(color.Gray{Y: 185}), image.Point{}, draw.Src)
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, source); err != nil {
		t.Fatal(err)
	}
	validated, err := translation.ValidateImageData(encoded.Bytes(), "image/png")
	if err != nil {
		t.Fatal(err)
	}
	root := paddleFakeModelRoot(t, "latin")
	for _, tc := range []struct {
		name, retried, want, reason string
		confidence                  float64
	}{
		{"confirmed", "Shipping options", "Shipping options", "fragment_retry_recovered", .96},
		{"uncertain", "Shipping options", "", "fragment_retry_unconfirmed_preserve_original", .43},
		{"unrelated", "Other results here", "", "fragment_retry_unconfirmed_preserve_original", .96},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := &PaddleEngine{root: root, timeout: time.Second, documentProfile: defaultPaddleDocumentProfile()}
			engine.detectOverride = func(context.Context, image.Image, image.Point, image.Point) ([]paddleRegion, detectorTransform, error) {
				return []paddleRegion{
					{Polygon: [4]paddlePoint{{15, 15}, {215, 15}, {215, 45}, {15, 45}}, Box: OCRBox{X: 15, Y: 15, Width: 200, Height: 30}, DetectorConfidence: .88},
					{Polygon: [4]paddlePoint{{20, 46}, {46, 46}, {46, 68}, {20, 68}}, Box: OCRBox{X: 20, Y: 46, Width: 26, Height: 22}, DetectorConfidence: .80},
				}, detectorTransform{InputWidth: 250, InputHeight: 70, ScaleX: 1, ScaleY: 1}, nil
			}
			calls := 0
			engine.recognizeOverride = func(_ context.Context, crop image.Image, _ recognizerPlan) (string, float64, string, error) {
				calls++
				switch {
				case crop.Bounds().Dx() < 50:
					return "tag", .35, "latin", nil
				case crop.Bounds().Dy() < 20:
					return tc.retried, tc.confidence, "latin", nil
				default:
					return "hip", .65, "latin", nil
				}
			}
			page, err := engine.RecognizeStructured(context.Background(), validated, "en")
			if err != nil {
				t.Fatal(err)
			}
			wantWords := 1
			if tc.want != "" {
				wantWords++
			}
			if calls != 3 || len(page.Words) != wantWords || page.Words[len(page.Words)-1].Text != "tag" ||
				(tc.want != "" && (page.Words[0].Text != tc.want || page.Words[0].SemanticReason != tc.reason)) {
				t.Fatalf("calls=%d words=%+v", calls, page.Words)
			}
			for _, region := range page.Diagnostics.Regions {
				if region.Text == "hip" && region.SemanticReason == tc.reason {
					return
				}
			}
			t.Errorf("missing retry diagnostic %q", tc.reason)
		})
	}
}
