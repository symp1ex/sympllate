package imagebatch

import (
	"context"
	"image"
	"image/color"
	"math"
	"sort"
	"strings"
	"unicode"

	"github.com/sympllate/translator/internal/ocr"
	"golang.org/x/image/font"
)

type controlInk struct {
	text, prefix image.Rectangle
}

// measureControlInk separates solid strokes from long borders and from
// clipped neighboring rows. A separate square component can be a checkbox
// or radio button and must stay outside both layout and cleanup.
func measureControlInk(source *image.NRGBA, region image.Rectangle) controlInk {
	if !region.In(source.Bounds()) || region.Dx() < 8 || region.Dx() > 360 || region.Dy() < 12 || region.Dy() > 70 {
		return controlInk{}
	}
	mask := image.NewGray(region)
	row := make([]int, region.Dx())
	for y := region.Min.Y; y < region.Max.Y; y++ {
		for i := range row {
			row[i] = structuralLuminance(source.NRGBAAt(region.Min.X+i, y))
		}
		sort.Ints(row)
		background := row[len(row)*3/4]
		if background < 170 {
			return controlInk{}
		}
		for x := region.Min.X; x < region.Max.X; x++ {
			if pixel := source.NRGBAAt(x, y); pixel.A == 255 && background-structuralLuminance(pixel) >= 14 {
				mask.SetGray(x, y, color.Gray{Y: 255})
			}
		}
	}

	var parts []image.Rectangle
	for _, part := range connectedComponents(mask) {
		box := part.bounds
		if len(part.pixels) < 3 || !box.In(region.Inset(1)) || box.Dy()*5 > region.Dy()*3 ||
			(box.Dx() <= 2 && box.Dy()*2 > region.Dy()) ||
			(box.Dy() < 3 && box.Dx() > region.Dx()/4) {
			continue
		}
		parts = append(parts, box)
	}
	sort.SliceStable(parts, func(i, j int) bool { return parts[i].Min.X < parts[j].Min.X })
	var bands []image.Rectangle
	for _, part := range parts {
		if part.Dy() < 4 {
			continue
		}
		joined := false
		for i, band := range bands {
			if overlapPixels(part.Min.Y, part.Max.Y, band.Min.Y, band.Max.Y) >= 2 {
				bands[i] = band.Union(part)
				joined = true
				break
			}
		}
		if !joined {
			bands = append(bands, part)
		}
	}
	if len(bands) != 1 {
		return controlInk{}
	}
	band := bands[0]
	var ink controlInk
	for _, part := range parts {
		if overlapPixels(part.Min.Y, part.Max.Y, band.Min.Y, band.Max.Y) == 0 {
			continue
		}
		if ink.text.Empty() && ink.prefix.Empty() && part.Dy() >= 9 &&
			absInt(part.Dx()-part.Dy()) <= max(2, part.Dy()/5) {
			ink.prefix = part
			continue
		}
		ink.text = ink.text.Union(part)
	}
	if !ink.prefix.Empty() && (ink.text.Empty() || ink.text.Min.X-ink.prefix.Max.X < 2 ||
		ink.text.Min.X-ink.prefix.Max.X > ink.prefix.Dy() || ink.prefix.Dy() < ink.text.Dy()) {
		ink.text = ink.text.Union(ink.prefix)
		ink.prefix = image.Rectangle{}
	}
	return ink
}

func boxForRectangle(rect image.Rectangle) ocr.OCRBox {
	return ocr.OCRBox{X: rect.Min.X, Y: rect.Min.Y, Width: rect.Dx(), Height: rect.Dy()}
}

func controlFontSize(fonts *fontCache, text string, ink image.Rectangle, preferred, minimum, maximum float64) (float64, error) {
	face, err := fonts.face(preferred)
	if err != nil {
		return 0, err
	}
	metrics, _ := font.BoundString(face, text)
	if metrics.Empty() || ink.Empty() {
		return 0, nil
	}
	width := float64(ink.Dx()*64) / float64(metrics.Max.X-metrics.Min.X)
	height := float64(ink.Dy()*64) / float64(metrics.Max.Y-metrics.Min.Y)
	if math.Min(width, height) < .62*math.Max(width, height) || max(width, height) > 1.2 {
		return 0, nil
	}
	maximumStep := math.Floor(maximum/fontSizeStep) * fontSizeStep
	return min(maximumStep, max(roundFontSizeUp(minimum), roundFontSize(preferred*(width+height)/2))), nil
}

type controlPlacement struct {
	ink, bounds image.Rectangle
	reason      string
	center      bool
}

func identifyControl(edges structuralEdgeMap, source *image.NRGBA, base image.Rectangle, ink controlInk, others []ocr.OCRBox) controlPlacement {
	text := ink.text
	if text.Empty() || text.Dy()*5 > base.Dy()*3 || text.Dx() < 8 {
		return controlPlacement{}
	}
	if !ink.prefix.Empty() {
		area := image.Rect(ink.prefix.Max.X+1, min(ink.prefix.Min.Y, text.Min.Y)-2, text.Max.X+text.Dy()*5, max(ink.prefix.Max.Y, text.Max.Y)+2)
		for _, other := range others {
			rect := ocrRectangle(other)
			if rect.Min.X > text.Max.X && overlapPixels(rect.Min.Y, rect.Max.Y, text.Min.Y, text.Max.Y) >= text.Dy()/2 {
				area.Max.X = min(area.Max.X, rect.Min.X)
			}
		}
		// Keep the expansion in the same surface as the label, including
		// when the structural parent is an entire document column.
		if x := edges.findVertical(text.Max.X, area.Max.X, 1, text.Min.Y, text.Max.Y); x >= 0 {
			area.Max.X = x
		}
		return controlPlacement{text, area.Intersect(source.Bounds()), "label_beside_graphic", false}
	}
	if rect, ok := compactControlRectangle(edges, text); ok {
		area := rect.Inset(1)
		if area.Dy() >= text.Dy() && area.Dy() <= text.Dy()*3 && area.Dx() <= text.Dy()*22 &&
			text.In(area) && area.Dy() < base.Dy()+text.Dy() {
			xMargin := min(text.Min.X-area.Min.X, area.Max.X-text.Max.X)
			centered := xMargin >= 0 && absInt(text.Min.X+text.Max.X-area.Min.X-area.Max.X) <= max(6, area.Dx()/6)
			if centered || text.Min.X-area.Min.X <= text.Dy() {
				return controlPlacement{text, area, "bordered_control_row", centered}
			}
		}
	}
	return controlPlacement{}
}

func compactControlRectangle(edges structuralEdgeMap, ink image.Rectangle) (image.Rectangle, bool) {
	h := ink.Dy()
	top := edges.findHorizontal(ink.Min.Y-2, ink.Min.Y-h, -1, ink.Min.X, ink.Max.X)
	bottom := edges.findHorizontal(ink.Max.Y+1, ink.Max.Y+h, 1, ink.Min.X, ink.Max.X)
	if top < 0 || bottom < 0 {
		return image.Rectangle{}, false
	}
	left := edges.findVertical(ink.Min.X-3, ink.Min.X-5*h, -1, top+1, bottom)
	right := edges.findVertical(ink.Max.X+2, ink.Max.X+16*h, 1, top+1, bottom)
	if left < 0 || right < 0 ||
		edges.findHorizontal(top, top, 1, left+2, right-1) < 0 ||
		edges.findHorizontal(bottom, bottom, 1, left+2, right-1) < 0 {
		return image.Rectangle{}, false
	}
	return image.Rect(left, top, right+1, bottom+1), true
}

func localControlPlacement(edges structuralEdgeMap, source *image.NRGBA, index int, boxes []ocr.OCRBox, inks []controlInk, parents []StructuralParent, fit TextFitResult, lines []RenderLineLayout, sourceText string) controlPlacement {
	base := ocrRectangle(boxes[index])
	ink := inks[index]
	if ink.text.Empty() {
		return controlPlacement{}
	}
	placement := identifyControl(edges, source, base, ink, boxes)
	if !ink.prefix.Empty() {
		// OCR padding makes consecutive option labels look like overlapping
		// paragraphs. Confirm repeated graphics at the same horizontal anchor.
		if isLocalityFallbackStrategy(fit.FallbackReason) && pairedOptionRows(index, boxes, inks, parents) {
			return placement
		}
		mark := ink.prefix
		square := edges.findHorizontal(mark.Min.Y, mark.Min.Y+1, 1, mark.Min.X+1, mark.Max.X-1) >= 0 &&
			edges.findHorizontal(mark.Max.Y-1, mark.Max.Y-2, -1, mark.Min.X+1, mark.Max.X-1) >= 0
		for _, line := range lines {
			if square && parents[index].Type == "document_column" && len(strings.Fields(sourceText)) == 1 &&
				line.X < mark.Min.X && line.X+line.Width > mark.Max.X {
				return placement
			}
		}
		return controlPlacement{}
	}
	contrast := controlInkContrast(source, ink.text)
	if numericFieldText(sourceText) && contrast <= 110 {
		if border, ok := edges.enclosingRectangle(boxForRectangle(ink.text), ink.text.Dy()); ok {
			area := ocrRectangle(border).Inset(1)
			if ink.text.In(area) && area.Dy() <= ink.text.Dy()*2 &&
				area.Min.X > base.Min.X && ink.text.Min.X-area.Min.X <= ink.text.Dy()/2 {
				return controlPlacement{ink.text, area, "bordered_numeric_field", false}
			}
		}
	}
	if placement.reason != "" && placement.center && len(strings.Fields(sourceText)) == 1 &&
		(len(fit.Lines) > 1 || (contrast <= 95 && pairedCompactControl(edges, source, index, inks, placement.bounds))) {
		return placement
	}
	aligned := 0
	for i, other := range inks {
		if i == index || other.text.Empty() {
			continue
		}
		if !other.prefix.Empty() && absInt(other.prefix.Min.X-ink.text.Min.X) <= 3 && pairedOptionRows(i, boxes, inks, parents) &&
			other.prefix.Min.Y >= ink.text.Max.Y+4 && other.prefix.Min.Y-ink.text.Max.Y <= 4*ink.text.Dy() {
			aligned++
		}
	}
	if aligned >= 2 {
		area := image.Rect(ink.text.Min.X-1, ink.text.Min.Y-2, ink.text.Max.X+ink.text.Dy(), ink.text.Max.Y+2)
		return controlPlacement{ink.text, area, "option_group_heading", false}
	}
	if contrast > 82 || base.Dy() < 2*ink.text.Dy() || len(fit.Lines) <= 1 || len([]rune(strings.Join(fit.Lines, ""))) > 7 {
		return controlPlacement{}
	}
	// Disabled table cells can have borders below the structural edge
	// threshold. Require a row of short, aligned, independently detected runs.
	right := base.Max.X
	aligned = 0
	for i, other := range inks {
		if i == index || other.text.Empty() || absInt(other.text.Min.Y-ink.text.Min.Y) > 3 ||
			horizontalBoxDistance(boxes[i], boxes[index]) > base.Dx()*4 {
			continue
		}
		aligned++
		if other.text.Min.X > ink.text.Max.X {
			right = min(right, other.text.Min.X-ink.text.Dy()/2)
		}
	}
	if aligned >= 2 {
		area := image.Rect(base.Min.X, ink.text.Min.Y-3, right, ink.text.Max.Y+3)
		return controlPlacement{ink.text, area, "aligned_control_row", false}
	}
	return controlPlacement{}
}

func pairedCompactControl(edges structuralEdgeMap, source *image.NRGBA, index int, inks []controlInk, bounds image.Rectangle) bool {
	for i, other := range inks {
		if i == index || other.text.Empty() || !other.prefix.Empty() ||
			other.text.Min.X >= bounds.Max.X+bounds.Dy()*6 || other.text.Max.X <= bounds.Min.X-bounds.Dy()*6 ||
			absInt(other.text.Min.Y-inks[index].text.Min.Y) > 2 || controlInkContrast(source, other.text) > 95 {
			continue
		}
		neighbor, ok := compactControlRectangle(edges, other.text)
		if ok && absInt(neighbor.Min.Y-bounds.Min.Y) <= 2 && absInt(neighbor.Max.Y-bounds.Max.Y) <= 2 &&
			horizontalBoxDistance(boxForRectangle(neighbor), boxForRectangle(bounds)) <= bounds.Dy() {
			return true
		}
	}
	return false
}

func pairedOptionRows(index int, boxes []ocr.OCRBox, inks []controlInk, parents []StructuralParent) bool {
	parent, mark := parents[index], inks[index].prefix
	if parent.Type != "table_cell" {
		return false
	}
	secondRow, secondColumn := false, false
	for i, other := range inks {
		peer := other.prefix
		if i == index || peer.Empty() || parents[i].Bounds.X != parent.Bounds.X || parents[i].Bounds.Width != parent.Bounds.Width {
			continue
		}
		if absInt(peer.Min.X-mark.Min.X) <= 2 && !peer.Overlaps(mark) &&
			absInt(peer.Min.Y-mark.Min.Y) <= 3*mark.Dy() && BoxesIntersect(boxes[i], boxes[index]) {
			secondRow = true
		}
		distance := horizontalBoxDistance(boxForRectangle(peer), boxForRectangle(mark))
		if absInt(peer.Min.Y-mark.Min.Y) <= 2 && distance > 2*mark.Dy() && distance < 10*mark.Dy() {
			secondColumn = true
		}
	}
	return secondRow && secondColumn
}

func isOptionGroupFieldLabel(index int, boxes []ocr.OCRBox, inks []controlInk, parents []StructuralParent) bool {
	text := inks[index].text
	if text.Empty() || !inks[index].prefix.Empty() {
		return false
	}
	for i, other := range inks {
		mark := other.prefix
		if mark.Empty() || absInt(mark.Min.X-text.Min.X) > 3 || text.Min.Y-mark.Max.Y < text.Dy() ||
			text.Min.Y-mark.Max.Y > 3*text.Dy() || !pairedOptionRows(i, boxes, inks, parents) {
			continue
		}
		return true
	}
	return false
}

func numericFieldText(text string) bool {
	digits := 0
	for _, r := range strings.TrimSpace(text) {
		if unicode.IsDigit(r) {
			digits++
		} else if !strings.ContainsRune(".,+-", r) {
			return false
		}
	}
	return digits >= 2
}

func controlInkContrast(source *image.NRGBA, ink image.Rectangle) int {
	minimum, maximum := 255, 0
	for y := ink.Min.Y; y < ink.Max.Y; y++ {
		for x := ink.Min.X; x < ink.Max.X; x++ {
			value := structuralLuminance(source.NRGBAAt(x, y))
			minimum, maximum = min(minimum, value), max(maximum, value)
		}
	}
	return maximum - minimum
}

func mixedControlLines(edges structuralEdgeMap, source *image.NRGBA, paragraph ocr.OCRParagraph, transform CoordinateTransform) []controlPlacement {
	if len(paragraph.Lines) != 3 {
		return nil
	}
	placements := make([]controlPlacement, len(paragraph.Lines))
	for i, line := range paragraph.Lines {
		if len(line.Words) != 1 || len([]rune(line.Text)) > 26 {
			return nil
		}
		base := ocrRectangle(TransformBox(line.Box, transform))
		ink := measureControlInk(source, base)
		if ink.text.Empty() || !ink.prefix.Empty() {
			return nil
		}
		placements[i].ink = ink.text
	}
	heading, label, value := placements[0].ink, placements[1].ink, placements[2].ink
	if heading.Dx()*2 >= label.Dx() || absInt(heading.Min.X-label.Min.X) > heading.Dy() ||
		heading.Max.Y > label.Min.Y-2 || label.Max.Y > value.Min.Y-2 {
		return nil
	}
	border, ok := edges.enclosingRectangle(boxForRectangle(value), value.Dy())
	if !ok || border.Height > value.Dy()*2 || border.Width < label.Dx()*2 || absInt(border.X-label.Min.X) > label.Dy() {
		return nil
	}
	// The middle line is a label on a distinct surface above an input.
	background := source.NRGBAAt(label.Min.X-2, label.Min.Y)
	if colorDistanceSquared(background, source.NRGBAAt(heading.Min.X-2, heading.Min.Y)) < 400 {
		return nil
	}
	placements[0].bounds = image.Rect(heading.Min.X-1, heading.Min.Y-2, border.X+border.Width-2, (heading.Max.Y+label.Min.Y)/2)
	placements[1].bounds = image.Rect(label.Min.X-1, (heading.Max.Y+label.Min.Y)/2, border.X+border.Width-2, border.Y-1)
	placements[2].bounds = image.Rect(value.Min.X+1, border.Y+1, border.X+border.Width-3, border.Y+border.Height-1)
	return placements
}

func (r *Renderer) fitControlLine(ctx context.Context, text string, placement controlPlacement, preferred float64, alignment string) (TextFitResult, RenderLineLayout, error) {
	bounds := placement.bounds
	for size := preferred; size >= r.config.MinimumFontSize; size -= fontSizeStep {
		if err := ctx.Err(); err != nil {
			return TextFitResult{}, RenderLineLayout{}, err
		}
		face, err := r.fonts.face(size)
		if err != nil {
			return TextFitResult{}, RenderLineLayout{}, err
		}
		width := measure(face, text)
		glyphs, _ := font.BoundString(face, text)
		if width > bounds.Dx() || glyphs.Empty() || (glyphs.Max.Y-glyphs.Min.Y).Ceil() > bounds.Dy() {
			continue
		}
		x := max(bounds.Min.X-glyphs.Min.X.Floor(), placement.ink.Min.X-glyphs.Min.X.Floor())
		if alignment == "center" {
			x = bounds.Min.X + (bounds.Dx()-width)/2
		}
		x = min(x, bounds.Max.X-max(width, glyphs.Max.X.Ceil()))
		if x+glyphs.Min.X.Floor() < bounds.Min.X {
			continue
		}
		baseline := (placement.ink.Min.Y + placement.ink.Max.Y - glyphs.Min.Y.Floor() - glyphs.Max.Y.Ceil()) / 2
		baseline = min(bounds.Max.Y-glyphs.Max.Y.Ceil(), max(bounds.Min.Y-glyphs.Min.Y.Floor(), baseline))
		metrics := face.Metrics()
		ascent := metrics.Ascent.Ceil()
		lineHeight := (metrics.Ascent + metrics.Descent).Ceil()
		fit := TextFitResult{Fits: true, FontSize: size, Lines: []string{text}, LineWidths: []int{width}, TextWidth: width,
			TextHeight: lineHeight, LineHeight: lineHeight, LineStep: lineHeight, Ascent: ascent,
			FontReduced: size < preferred, FallbackReason: placement.reason}
		return fit, RenderLineLayout{Text: text, X: x, BaselineY: baseline, Width: width}, nil
	}
	return TextFitResult{}, RenderLineLayout{}, nil
}

func controlText(paragraph ocr.OCRParagraph) bool {
	return len(paragraph.Lines) == 1 && len(paragraph.Lines[0].Words) == 1 &&
		len([]rune(paragraph.Text)) <= 26 && len(strings.Fields(paragraph.Text)) <= 4
}

func recoveredPaddleLine(paragraph ocr.OCRParagraph) bool {
	return len(paragraph.Lines) == 1 && len(paragraph.Lines[0].Words) == 1 &&
		paragraph.Lines[0].Words[0].SemanticReason == "fragment_retry_recovered"
}

func (r *Renderer) fitControlLines(ctx context.Context, paragraph ocr.OCRParagraph, translation string, placements []controlPlacement, preferred float64) (TextFitResult, []RenderLineLayout, float64, error) {
	texts := nonEmptyTextLines(translation)
	if len(placements) != len(texts) {
		return TextFitResult{FallbackReason: "unmapped_control_lines"}, nil, 0, nil
	}
	var sizes []float64
	for i, placement := range placements {
		size, err := controlFontSize(r.fonts, paragraph.Lines[i].Text, placement.ink, preferred, r.config.MinimumFontSize, r.config.MaximumFontSize)
		if err != nil {
			return TextFitResult{}, nil, 0, err
		}
		if size > 0 {
			sizes = append(sizes, size)
		}
	}
	if len(sizes) != len(placements) {
		return TextFitResult{FallbackReason: "control_ink_geometry_unconfirmed"}, nil, 0, nil
	}
	estimate := sizes[0]
	for _, size := range sizes[1:] {
		estimate = min(estimate, size)
	}
	size := estimate
	result := TextFitResult{FallbackReason: "control_line_cannot_fit"}
	for size >= r.config.MinimumFontSize {
		layouts := make([]RenderLineLayout, 0, len(placements))
		for i, placement := range placements {
			alignment := "left"
			if placement.center {
				alignment = "center"
			}
			fit, line, err := r.fitControlLine(ctx, texts[i], placement, size, alignment)
			if err != nil {
				return TextFitResult{}, nil, 0, err
			}
			if !fit.Fits {
				return TextFitResult{FallbackReason: "control_line_cannot_fit"}, nil, 0, nil
			}
			if fit.FontSize < size {
				size = fit.FontSize
				break
			}
			result = fit
			layouts = append(layouts, line)
		}
		if len(layouts) == len(placements) {
			result.Lines = texts
			result.LineWidths = nil
			result.FontReduced = size < estimate
			for _, line := range layouts {
				result.LineWidths = append(result.LineWidths, line.Width)
				result.TextWidth = max(result.TextWidth, line.Width)
			}
			if len(layouts) > 1 {
				result.FallbackReason = "independent_control_lines"
				baselineSpan := layouts[len(layouts)-1].BaselineY - layouts[0].BaselineY
				result.LineStep = baselineSpan / (len(layouts) - 1)
				result.TextHeight += baselineSpan
			}
			return result, layouts, estimate, nil
		}
	}
	return result, nil, 0, nil
}

type controlCleanupRow struct {
	bounds     image.Rectangle
	background color.NRGBA
}

func controlCleanupMask(source *image.NRGBA, ink image.Rectangle, claimed *image.Gray) (*image.Gray, []controlCleanupRow, string) {
	region := ink.Inset(-1)
	if ink.Empty() || !region.In(source.Bounds().Inset(1)) {
		return nil, nil, "control_cleanup_outside_image"
	}
	mask := image.NewGray(region)
	rows := make([]controlCleanupRow, 0, region.Dy())
	pixels := 0
	for y := region.Min.Y; y < region.Max.Y; y++ {
		left, right := source.NRGBAAt(region.Min.X-1, y), source.NRGBAAt(region.Max.X, y)
		if left.A != 255 || right.A != 255 || absInt(structuralLuminance(left)-structuralLuminance(right)) > 20 {
			return nil, nil, "control_cleanup_background_mismatch"
		}
		background := color.NRGBA{R: uint8((int(left.R) + int(right.R)) / 2), G: uint8((int(left.G) + int(right.G)) / 2), B: uint8((int(left.B) + int(right.B)) / 2), A: 255}
		threshold := min(structuralLuminance(left), structuralLuminance(right)) - 3
		for x := region.Min.X; x < region.Max.X; x++ {
			pixel := source.NRGBAAt(x, y)
			if pixel.A != 255 {
				return nil, nil, "control_cleanup_background_mismatch"
			}
			if claimed.GrayAt(x, y).Y != 0 {
				return nil, nil, textMaskOverlapCode
			}
			if structuralLuminance(pixel) <= threshold {
				mask.SetGray(x, y, color.Gray{Y: 255})
				pixels++
			}
		}
		rows = append(rows, controlCleanupRow{bounds: image.Rect(region.Min.X, y, region.Max.X, y+1), background: background})
	}
	if pixels < ink.Dx() || pixels*20 > region.Dx()*region.Dy()*17 {
		return nil, nil, textMaskLowConfidenceCode
	}
	return mask, rows, ""
}
