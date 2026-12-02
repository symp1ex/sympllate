package ocr

import (
	"image"
	"strings"
	"unicode"
)

// FragmentRetryBox identifies short recognition results backed by a much
// longer row of visible strokes. Small isolated marks do not qualify.
func FragmentRetryBox(source image.Image, box OCRBox, text string) (OCRBox, bool) {
	letters := 0
	for _, r := range strings.TrimSpace(text) {
		if !unicode.IsLetter(r) {
			return OCRBox{}, false
		}
		letters++
	}
	if letters < 1 || letters > 4 || box.Width < box.Height*5 || box.Height < 8 || box.Height > 96 || box.Width > 1024 {
		return OCRBox{}, false
	}
	region := image.Rect(box.X, box.Y, box.X+box.Width, box.Y+box.Height).Intersect(source.Bounds())
	if region.Empty() {
		return OCRBox{}, false
	}
	var ink image.Rectangle
	columns := make([]bool, region.Dx())
	for y := region.Min.Y + 1; y < region.Max.Y-1; y++ {
		var row image.Rectangle
		for x := region.Min.X + 1; x < region.Max.X-1; x++ {
			r, g, b, a := source.At(x, y).RGBA()
			if a == 65535 && (r*30+g*59+b*11)/100 < 36000 {
				row = row.Union(image.Rect(x, y, x+1, y+1))
			}
		}
		if row.Empty() || row.Dx() < region.Dx()/3 {
			continue
		}
		ink = ink.Union(row)
		for x := row.Min.X; x < row.Max.X; x++ {
			r, g, b, _ := source.At(x, y).RGBA()
			if (r*30+g*59+b*11)/100 < 36000 {
				columns[x-region.Min.X] = true
			}
		}
	}
	occupied, runs := 0, 0
	for i, marked := range columns {
		if marked {
			occupied++
			if i == 0 || !columns[i-1] {
				runs++
			}
		}
	}
	if ink.Dy() < 5 || ink.Dy()*2 > region.Dy() || ink.Dx() < region.Dx()/2 ||
		occupied < ink.Dy()*(letters+2) || runs < letters+3 {
		return OCRBox{}, false
	}
	crop := ink.Inset(-max(2, ink.Dy()/4)).Intersect(region)
	return OCRBox{X: crop.Min.X, Y: crop.Min.Y, Width: crop.Dx(), Height: crop.Dy()}, true
}

func plausibleFragmentRetry(before, after string, confidence float64) bool {
	if confidence < .75 || len(strings.Fields(after)) < 2 ||
		!strings.Contains(strings.ToLower(after), strings.ToLower(before)) {
		return false
	}
	letters := 0
	for _, r := range after {
		if unicode.IsLetter(r) {
			letters++
		}
	}
	return letters >= max(8, len([]rune(before))*3)
}

func tightenRecoveredRegion(region paddleRegion, crop OCRBox) paddleRegion {
	// Keep space for the faint fringe omitted by the retry crop, leaving
	// the unrelated graphic outside its horizontal footprint.
	top := max(region.Box.Y, crop.Y-3)
	bottom := min(region.Box.Y+region.Box.Height, crop.Y+crop.Height+3)
	region.Box = OCRBox{X: crop.X, Y: top, Width: crop.Width, Height: bottom - top}
	left, right := float64(crop.X), float64(crop.X+crop.Width)
	region.Polygon = [4]paddlePoint{
		{left, float64(top)}, {right, float64(top)},
		{right, float64(bottom)}, {left, float64(bottom)},
	}
	return region
}
