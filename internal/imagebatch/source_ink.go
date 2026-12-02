package imagebatch

import (
	"image"
	"image/color"
	"math"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/sympllate/translator/internal/ocr"
	"golang.org/x/image/font"
)

const minimumPaddedFontRatio = 1.8

// refineShortLabelTypography uses the original pixels as a second opinion on
// padded detector geometry. Apply it after local normalization so estimates
// derived from ink cannot be compared with a neighbor's padded line height.
func refineShortLabelTypography(source *image.NRGBA, fonts *fontCache, paragraph ocr.OCRParagraph, transform CoordinateTransform, minimum float64, estimate *FontStyleEstimate) (string, error) {
	if len(paragraph.Lines) != 1 || len(paragraph.Lines[0].Words) != 1 || estimate.FontSize < minimum*minimumPaddedFontRatio {
		return "", nil
	}
	line := paragraph.Lines[0]
	text := strings.TrimSpace(line.Text)
	if runes := utf8.RuneCountInString(text); runes < 2 || runes > 8 {
		return "", nil
	}
	offset := source.Bounds().Min
	region := ocrRectangle(TransformBox(line.Box, transform)).Add(offset)
	if !region.In(source.Bounds()) || region.Dx() < 8 || region.Dx() > 256 || region.Dy() < 8 || region.Dy() > 128 {
		return "", nil
	}

	face, err := fonts.face(estimate.FontSize)
	if err != nil {
		return "", err
	}
	for _, character := range text {
		if _, ok := face.GlyphAdvance(character); !ok {
			return "", nil
		}
	}
	metrics, _ := font.BoundString(face, text)
	if metrics.Empty() {
		return "", nil
	}
	metricWidth := float64(metrics.Max.X-metrics.Min.X) / 64
	metricHeight := float64(metrics.Max.Y-metrics.Min.Y) / 64

	var ink image.Rectangle
	var size float64
	runs, clipped := shortLabelInkRuns(source, region)
	for _, run := range runs {
		// Require independent evidence of generous padding and agreement
		// between width and height. A checkbox may have the right width for
		// a short word, but its aspect ratio usually disagrees with the font.
		if run.Dx() < 5 || run.Dy() < 5 || run.Dx()*3 > region.Dx()*2 || run.Dy()*2 > region.Dy() ||
			absInt(run.Min.X+run.Max.X-region.Min.X-region.Max.X)*2 > region.Dx() ||
			absInt(run.Min.Y+run.Max.Y-region.Min.Y-region.Max.Y)*2 > region.Dy() {
			continue
		}
		widthRatio := float64(run.Dx()) / metricWidth
		heightRatio := float64(run.Dy()) / metricHeight
		if math.Min(widthRatio, heightRatio) < .75*math.Max(widthRatio, heightRatio) {
			continue
		}
		if !ink.Empty() {
			return "ambiguous_visible_ink", nil
		}
		ink = run
		size = estimate.FontSize * (widthRatio + heightRatio) / 2
	}
	if ink.Empty() || estimate.FontSize < math.Max(minimum, size)*minimumPaddedFontRatio {
		return "", nil
	}
	for _, component := range clipped {
		if ink.In(component) {
			// The visible strokes sit inside a cropped graphic. The full
			// control and other marks inside it cannot be checked here.
			return "clipped_ink_container", nil
		}
	}
	ink = ink.Sub(offset)
	estimate.VisibleInkBox = &ocr.OCRBox{X: ink.Min.X, Y: ink.Min.Y, Width: ink.Dx(), Height: ink.Dy()}
	estimate.BeforeInkFontSize = estimate.FontSize
	estimate.FontSize = roundFontSize(math.Max(minimum, size))
	return "padded_ocr_box", nil
}

func shortLabelInkRuns(source *image.NRGBA, region image.Rectangle) (runs, clipped []image.Rectangle) {
	pixels := make([]color.NRGBA, 0, region.Dx()*region.Dy())
	for y := region.Min.Y; y < region.Max.Y; y++ {
		for x := region.Min.X; x < region.Max.X; x++ {
			pixels = append(pixels, source.NRGBAAt(x, y))
		}
	}
	background := medianColor(pixels)
	if background.A != 255 {
		return nil, nil
	}
	luminance := Luminance(background)
	mask := image.NewGray(region)
	backgroundPixels := 0
	for index, pixel := range pixels {
		if pixel.A != 255 {
			continue
		}
		difference := luminance - Luminance(pixel)
		if math.Abs(difference) <= .08 {
			backgroundPixels++
		}
		// Trace the stroke edges while recording their darker cores.
		switch {
		case difference >= .5:
			mask.Pix[index] = 255
		case difference >= .26:
			mask.Pix[index] = 1
		}
	}
	if backgroundPixels*5 < len(pixels)*3 {
		return nil, nil
	}

	var parts []image.Rectangle
	for _, component := range connectedComponents(mask) {
		box := component.bounds
		// Edge fragments may contain neighboring rows. A large component
		// can be the outline of an input or several connected graphics.
		if !box.In(region.Inset(1)) {
			clipped = append(clipped, box)
			continue
		}
		if len(component.pixels) < 2 || box.Dy()*2 > region.Dy() {
			continue
		}
		parts = append(parts, box)
	}
	sort.SliceStable(parts, func(i, j int) bool { return parts[i].Min.X < parts[j].Min.X })
	for _, part := range parts {
		merged := false
		for index, run := range runs {
			gap := part.Min.X - run.Max.X
			verticalGap := max(part.Min.Y-run.Max.Y, run.Min.Y-part.Max.Y)
			if gap <= max(2, (min(run.Dy(), part.Dy())+2)/2) && verticalGap <= 0 {
				runs[index] = run.Union(part)
				merged = true
				break
			}
		}
		if !merged {
			runs = append(runs, part)
		}
	}
	reliable := runs[:0]
	for _, run := range runs {
		darkPixels := 0
		for y := run.Min.Y; y < run.Max.Y; y++ {
			for x := run.Min.X; x < run.Max.X; x++ {
				if mask.GrayAt(x, y).Y == 255 {
					darkPixels++
				}
			}
		}
		// Faint icons and control borders can match the aspect ratio of
		// a short word. Require a core with enough contrast to trust the run.
		if darkPixels >= run.Dx() {
			reliable = append(reliable, run)
		}
	}
	return reliable, clipped
}
