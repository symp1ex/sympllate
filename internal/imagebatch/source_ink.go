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

const (
	minimumPaddedFontRatio = 1.8
	shortLabelInkTolerance = 2 // Pixel allowance for raster rounding and different translated glyphs.
)

func shortLabelRegion(source *image.NRGBA, paragraph ocr.OCRParagraph, transform CoordinateTransform) (string, image.Rectangle) {
	if len(paragraph.Lines) != 1 || len(paragraph.Lines[0].Words) != 1 {
		return "", image.Rectangle{}
	}
	line := paragraph.Lines[0]
	text := strings.TrimSpace(line.Text)
	region := ocrRectangle(TransformBox(line.Box, transform)).Add(source.Bounds().Min)
	if runes := utf8.RuneCountInString(text); runes < 2 || runes > 8 ||
		!region.In(source.Bounds()) || region.Dx() < 8 || region.Dx() > 256 || region.Dy() < 8 || region.Dy() > 128 {
		return "", image.Rectangle{}
	}
	return text, region
}

func centeredShortLabelInk(ink, region image.Rectangle) bool {
	return absInt(ink.Min.X+ink.Max.X-region.Min.X-region.Max.X)*2 <= region.Dx() &&
		absInt(ink.Min.Y+ink.Max.Y-region.Min.Y-region.Max.Y)*2 <= region.Dy()
}

// refineShortLabelTypography uses the original pixels as a second opinion on
// padded detector geometry. Apply it after local normalization so estimates
// derived from ink cannot be compared with a neighbor's padded line height.
func refineShortLabelTypography(source *image.NRGBA, fonts *fontCache, paragraph ocr.OCRParagraph, transform CoordinateTransform, minimum float64, estimate *FontStyleEstimate) (string, error) {
	if estimate.FontSize < minimum*minimumPaddedFontRatio {
		return "", nil
	}
	text, region := shortLabelRegion(source, paragraph, transform)
	if region.Empty() {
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
		if run.Dx() < 5 || run.Dy() < 5 || run.Dx()*3 > region.Dx()*2 || run.Dy()*2 > region.Dy() || !centeredShortLabelInk(run, region) {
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
	inkBox := boxForRectangle(ink.Sub(source.Bounds().Min))
	estimate.VisibleInkBox = &inkBox
	estimate.BeforeInkFontSize = estimate.FontSize
	estimate.FontSize = roundFontSize(math.Max(minimum, size))
	return "padded_ocr_box", nil
}

// paddedShortLabelSize checks moderate inflation after the initial layout has
// already had a chance to shrink the translation or recognize a control.
func (r *Renderer) paddedShortLabelSize(source *image.NRGBA, edges structuralEdgeMap, paragraph ocr.OCRParagraph, transform CoordinateTransform, preferred float64, fit TextFitResult) (float64, ocr.OCRBox, error) {
	text, region := shortLabelRegion(source, paragraph, transform)
	if region.Empty() || !region.In(source.Bounds().Inset(1)) || len(strings.Fields(text)) != 1 {
		return 0, ocr.OCRBox{}, nil
	}
	measured := measureControlInk(source, region)
	ink := measured.text
	if !measured.prefix.Empty() || ink.Dx() < 5 || ink.Dy() < 5 || ink.Dy()*5 > region.Dy()*3 || !centeredShortLabelInk(ink, region) ||
		identifyControl(edges, source, region, measured, nil).reason != "" {
		return 0, ocr.OCRBox{}, nil
	}
	height, err := textInkHeight(r.fonts, fit.Lines[0], fit.FontSize)
	if err != nil || height-ink.Dy() <= shortLabelInkTolerance {
		return 0, ocr.OCRBox{}, err
	}
	runs, clipped := shortLabelInkRuns(source, region)
	if len(runs) != 1 || !runs[0].In(ink.Inset(-1)) || !ink.In(runs[0].Inset(-2)) {
		return 0, ocr.OCRBox{}, nil
	}
	for _, component := range clipped {
		if overlapPixels(component.Min.Y, component.Max.Y, ink.Min.Y, ink.Max.Y) > 0 {
			return 0, ocr.OCRBox{}, nil
		}
	}
	// A radio button or checkbox can be taller than the glyphs or lie just
	// outside the detector box. Look for the prefix in a band around the ink.
	markArea := image.Rect(ink.Min.X-3*ink.Dy(), ink.Min.Y-ink.Dy(), ink.Max.X+2, ink.Max.Y+ink.Dy()).Intersect(source.Bounds())
	if !measureControlInk(source, markArea).prefix.Empty() {
		return 0, ocr.OCRBox{}, nil
	}
	supported, err := r.supportsText(text)
	if err != nil || !supported {
		return 0, ocr.OCRBox{}, err
	}
	size, err := controlFontSize(r.fonts, text, ink, preferred, r.config.MinimumFontSize, preferred)
	if err != nil || size == 0 || size > preferred*.85 || size >= fit.FontSize {
		return 0, ocr.OCRBox{}, err
	}
	// Source glyph metrics establish the estimate. Translated glyphs can
	// extend farther above or below the baseline at the same font size.
	projectedHeight, err := textInkHeight(r.fonts, fit.Lines[0], size)
	if err != nil {
		return 0, ocr.OCRBox{}, err
	}
	if limit := ink.Dy() + shortLabelInkTolerance; projectedHeight > limit {
		scaled := size * float64(limit) / float64(projectedHeight)
		size = max(roundFontSizeUp(r.config.MinimumFontSize), math.Floor(scaled/fontSizeStep)*fontSizeStep)
	}
	return size, boxForRectangle(ink.Sub(source.Bounds().Min)), nil
}

func textInkHeight(fonts *fontCache, text string, size float64) (int, error) {
	face, err := fonts.face(size)
	if err != nil {
		return 0, err
	}
	bounds, _ := font.BoundString(face, text)
	return bounds.Max.Y.Ceil() - bounds.Min.Y.Floor(), nil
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
