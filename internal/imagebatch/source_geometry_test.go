package imagebatch

import (
	"context"
	"image"
	"image/color"
	"slices"
	"strings"
	"testing"

	"github.com/sympllate/translator/internal/ocr"
)

func TestPrepareKeepsEmptySpaceParagraphAABBOverlap(t *testing.T) {
	paragraphs := []ocr.OCRParagraph{
		geometryParagraph("a", 95, []ocr.OCRBox{{X: 10, Y: 10, Width: 220, Height: 18}, {X: 10, Y: 72, Width: 220, Height: 18}}),
		geometryParagraph("b", 94, []ocr.OCRBox{{X: 90, Y: 40, Width: 80, Height: 18}}),
	}
	document := prepareGeometryDocument(t, paragraphs, []TranslatedBlock{
		{ID: "a", TranslatedText: "First group", Status: "translated"},
		{ID: "b", TranslatedText: "Middle label", Status: "translated"},
	})
	if len(document.Blocks) != 2 || len(document.SkippedBlocks) != 0 {
		t.Fatalf("rendered=%d skipped=%+v", len(document.Blocks), document.SkippedBlocks)
	}
	if len(document.Collisions) != 1 || document.Collisions[0].CollisionClass != "aabb_only" || document.Collisions[0].Decision != "kept_both" {
		t.Fatalf("collisions=%+v", document.Collisions)
	}
}

func TestPrepareKeepsSemanticallyIndependentOverlappingText(t *testing.T) {
	paragraphs := []ocr.OCRParagraph{
		geometryParagraph("preferred", 98, []ocr.OCRBox{{X: 20, Y: 20, Width: 120, Height: 24}}),
		geometryParagraph("lower", 72, []ocr.OCRBox{{X: 35, Y: 22, Width: 110, Height: 24}}),
	}
	document := prepareGeometryDocument(t, paragraphs, []TranslatedBlock{
		{ID: "preferred", TranslatedText: "Primary", Status: "translated"},
		{ID: "lower", TranslatedText: "Secondary", Status: "translated"},
	})
	if len(document.Blocks) != 2 || len(document.SkippedBlocks) != 0 {
		t.Fatalf("blocks=%+v skipped=%+v", document.Blocks, document.SkippedBlocks)
	}
	if len(document.Collisions) != 1 || document.Collisions[0].CollisionClass != "ambiguous_overlap" || document.Collisions[0].Decision != "kept_both" {
		t.Fatalf("collisions=%+v", document.Collisions)
	}
}

func TestPrepareKeepsDuplicateWinnerDeterministically(t *testing.T) {
	paragraphs := []ocr.OCRParagraph{
		geometryParagraph("weak", 70, []ocr.OCRBox{{X: 20, Y: 20, Width: 120, Height: 24}}),
		geometryParagraph("strong", 96, []ocr.OCRBox{{X: 21, Y: 20, Width: 120, Height: 24}}),
	}
	paragraphs[0].Text, paragraphs[1].Text = "Duplicate text", "Duplicate text"
	paragraphs[0].Lines[0].Text, paragraphs[1].Lines[0].Text = "Duplicate text", "Duplicate text"
	paragraphs[0].Lines[0].Words[0].Text, paragraphs[1].Lines[0].Words[0].Text = "Duplicate text", "Duplicate text"
	document := prepareGeometryDocument(t, paragraphs, []TranslatedBlock{
		{ID: "weak", TranslatedText: "Weak", Status: "translated"},
		{ID: "strong", TranslatedText: "Strong", Status: "translated"},
	})
	if len(document.Blocks) != 1 || document.Blocks[0].ID != "strong" || len(document.SkippedBlocks) != 0 || len(document.DeduplicatedBlocks) != 1 || document.DeduplicatedBlocks[0].DuplicateOf != "strong" {
		t.Fatalf("blocks=%+v skipped=%+v", document.Blocks, document.SkippedBlocks)
	}
	if metrics := document.PipelineMetrics; metrics.RenderedBlocks != 1 || metrics.DeduplicatedBlocks != 1 || metrics.HardFailedBlocks != 0 {
		t.Fatalf("metrics=%+v", metrics)
	}
}

func TestContainedFragmentCannotBeatCompleteParagraphOnConfidence(t *testing.T) {
	large := geometryParagraph("paragraph", 99.33, []ocr.OCRBox{{X: 10, Y: 10, Width: 280, Height: 22}})
	large.Text = "the engine serial number equally qualified service facility"
	large.Lines[0].Text = large.Text
	large.Lines[0].Words[0].Text = large.Text
	fragment := geometryParagraph("fragment", 99.99, []ocr.OCRBox{{X: 130, Y: 10, Width: 48, Height: 22}})
	fragment.Text, fragment.Lines[0].Text, fragment.Lines[0].Words[0].Text = "equally", "equally", "equally"
	document := prepareGeometryDocument(t, []ocr.OCRParagraph{large, fragment}, []TranslatedBlock{
		{ID: "paragraph", TranslatedText: "полный перевод абзаца", Status: "translated"},
		{ID: "fragment", TranslatedText: "равно", Status: "translated"},
	})
	if len(document.Blocks) != 1 || document.Blocks[0].ID != "paragraph" || len(document.DeduplicatedBlocks) != 1 || document.DeduplicatedBlocks[0].DuplicateOf != "paragraph" {
		t.Fatalf("document=%+v", document)
	}
	if document.PipelineMetrics.HardFailedBlocks != 0 || document.PipelineMetrics.DeduplicatedBlocks != 1 {
		t.Fatalf("metrics=%+v", document.PipelineMetrics)
	}
}

func TestPrepareRendersParagraphWithMisreadOCRFragment(t *testing.T) {
	full, fragment := screenshotOverlapParagraphs()
	directory := t.TempDir()
	writeTestFont(t, directory)
	renderer, err := NewRenderer(directory, DefaultRenderConfig(), &fakeInpaintEngine{})
	if err != nil {
		t.Fatal(err)
	}
	defer renderer.Close()

	background := color.NRGBA{R: 248, G: 248, B: 248, A: 255}
	source := solidNRGBA(1195, 520, background)
	for _, line := range full.Lines {
		drawSyntheticWord(source, line.Box)
	}
	// The heading has a long stroke joined to several glyphs and a separate
	// graphic rule inside its OCR box.
	const strokeY, graphicY = 194, 206
	drawStructuralTestHorizontal(source, 60, 129, strokeY)
	drawStructuralTestHorizontal(source, 250, 319, graphicY)
	for x := 60; x <= 129; x++ {
		if x%5 < 2 {
			for y := strokeY + 1; y <= 201; y++ {
				source.SetNRGBA(x, y, color.NRGBA{A: 255})
			}
		}
	}
	const topDivider, bottomDivider = 173, 288
	divider := color.NRGBA{R: 221, G: 221, B: 221, A: 255}
	for x := 14; x < 1169; x++ {
		source.SetNRGBA(x, topDivider, divider)
		source.SetNRGBA(x, bottomDivider, divider)
	}
	page := ocr.OCRPage{
		Image:       ocr.OCRImageInfo{Width: 1195, Height: 520},
		Paragraphs:  []ocr.OCRParagraph{full, fragment},
		Diagnostics: ocr.OCRDiagnostics{Backend: "paddleocr"},
	}
	const fullTranslation = "Почему вам стоит покупать у нас, а не у других поставщиков?\n\nМы – компания с 12-летним опытом производства высококачественных аксессуаров для часов из нержавеющей стали (корпуса, ремешки, стрелки) и роскошной упаковки (коробочки для часов, шкатулки для ювелирных изделий). Мы предлагаем индивидуальные решения для клиентов по всему миру, гарантируя строгий контроль качества, высокое мастерство и надежные сроки поставки!"
	translation := TranslationDocument{Blocks: []TranslatedBlock{
		{ID: full.ID, SourceText: full.Text, TranslatedText: fullTranslation, Status: "translated"},
		{ID: fragment.ID, SourceText: fragment.Text, TranslatedText: "Гарантия качества!", Status: "translated"},
	}}
	ctx := context.Background()
	document, err := renderer.Prepare(ctx, source, page, translation)
	if err != nil {
		t.Fatal(err)
	}
	if len(document.Blocks) != 1 || document.Blocks[0].ID != full.ID || len(document.SkippedBlocks) != 0 {
		var rendered []string
		for _, block := range document.Blocks {
			rendered = append(rendered, block.ID)
		}
		t.Fatalf("rendered=%v, fates=%+v, collisions=%+v, metrics=%+v", rendered, document.BlockFates, document.Collisions, document.PipelineMetrics)
	}
	if len(document.DeduplicatedBlocks) != 1 {
		t.Fatalf("duplicates=%d, collisions=%+v", len(document.DeduplicatedBlocks), document.Collisions)
	}
	duplicate := document.DeduplicatedBlocks[0]
	if duplicate.ID != fragment.ID || duplicate.DuplicateOf != full.ID || duplicate.Reason != "contained_ocr_fragment" {
		t.Fatalf("block=%s duplicateOf=%s reason=%s", duplicate.ID, duplicate.DuplicateOf, duplicate.Reason)
	}
	if len(document.Collisions) != 1 || document.Collisions[0].CollisionClass != "contained_fragment" ||
		document.Collisions[0].Decision != "kept_"+full.ID || document.Collisions[0].ParagraphOverlapRatio != .92 ||
		document.Collisions[0].TextRegionOverlapRatio != .807 {
		t.Fatalf("collisions=%+v", document.Collisions)
	}
	block := document.Blocks[0]
	if block.TextBox.X < full.Box.X || block.TextBox.Y <= topDivider || block.TextBox.Y+block.TextBox.Height > bottomDivider {
		t.Errorf("placement=%+v outside the source section", block.TextBox)
	}
	cleaned, document, _, err := renderer.Clean(ctx, source, document)
	if err != nil {
		t.Fatal(err)
	}
	for x := 60; x <= 129; x++ {
		if got := cleaned.NRGBAAt(x, strokeY); got != background {
			t.Fatalf("source glyph stroke remained at (%d,%d): %v", x, strokeY, got)
		}
	}
	assertUnchangedPixels(t, source, cleaned, image.Rect(250, graphicY, 320, graphicY+1))
	if err := renderer.Draw(ctx, cleaned, document); err != nil {
		t.Fatal(err)
	}
	assertUnchangedPixels(t, source, cleaned, image.Rect(14, topDivider, 1169, topDivider+1))
	assertUnchangedPixels(t, source, cleaned, image.Rect(14, bottomDivider, 1169, bottomDivider+1))
	metrics := document.PipelineMetrics
	if metrics.RenderedBlocks != 1 || metrics.DeduplicatedBlocks != 1 || metrics.HardFailedBlocks != 0 {
		t.Fatalf("metrics=%+v", metrics)
	}
	if len(document.Blocks) != 1 || document.Blocks[0].ID != full.ID ||
		!slices.Equal(strings.Fields(strings.Join(document.Blocks[0].Lines, " ")), strings.Fields(fullTranslation)) {
		t.Fatal("the drawn lines must contain the complete paragraph translation")
	}
}

func TestResolveSourceCollisionsKeepsIndependentLineFragments(t *testing.T) {
	tests := []struct {
		name       string
		text       string
		dx         int
		dy         int
		lineSuffix string
	}{
		{name: "unrelated caption in the same position", text: "售后部！"},
		{name: "two differing characters", text: "内促障！"},
		{name: "matching suffix outside its horizontal position", text: "内保障！", dx: -100},
		{name: "matching suffix on a different row", text: "内保障！", dy: -63},
		{name: "two plausible text spans", text: "内保保", dx: -6, lineSuffix: "为保保保保"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			full, fragment := screenshotOverlapParagraphs()
			if test.lineSuffix != "" {
				lastLine := &full.Lines[len(full.Lines)-1]
				lastLine.Text = strings.TrimSuffix(lastLine.Text, "期为保障!") + test.lineSuffix
				lastLine.Words[0].Text = lastLine.Text
				full.Text = strings.TrimSuffix(full.Text, "期为保障!") + test.lineSuffix
			}
			fragment.Box.X += test.dx
			fragment.Box.Y += test.dy
			line := &fragment.Lines[0]
			fragment.Text, line.Text, line.Words[0].Text = test.text, test.text, test.text
			line.Box, line.Words[0].Box = fragment.Box, fragment.Box
			for index := range line.Words[0].Polygon {
				line.Words[0].Polygon[index].X += float64(test.dx)
				line.Words[0].Polygon[index].Y += float64(test.dy)
			}
			transform, _ := NewCoordinateTransform(1195, 520, 1195, 520)
			candidates := []renderCandidate{
				{index: 0, paragraph: fragment, geometry: sourceTextGeometry(fragment, transform, 1195, 520)},
				{index: 1, paragraph: full, geometry: sourceTextGeometry(full, transform, 1195, 520)},
			}
			rejected, collisions := resolveSourceCollisions(candidates)
			if len(rejected) != 0 || len(collisions) != 1 || collisions[0].CollisionClass != "ambiguous_overlap" ||
				collisions[0].Decision != "kept_both" || collisions[0].ParagraphOverlapRatio < .9 || collisions[0].TextRegionOverlapRatio < .8 {
				t.Fatalf("rejected=%+v, collisions=%+v", rejected, collisions)
			}
		})
	}
}

// Use the recognized lines, boxes, and polygons from the saved Screenshot_1 run.
func screenshotOverlapParagraphs() (ocr.OCRParagraph, ocr.OCRParagraph) {
	full := geometryParagraph("p1-b4-par1", 98.71645746407684, []ocr.OCRBox{
		{X: 14, Y: 188, Width: 532, Height: 23},
		{X: 11, Y: 221, Width: 1138, Height: 25},
		{X: 14, Y: 251, Width: 477, Height: 22},
	})
	lines := []string{
		"为什么您应该从我们这里购买而不是从其他供应商那里购买?",
		"我们是一家拥有12年经验的优质不锈钢手表配件（表壳、表带、指针）和奢华包装（手表盒、珠宝盒）制造商。我们为全球客户提供定制解决方",
		"案，以严格的质量控制、精湛的工艺和可靠的交货期为保障!",
	}
	polygons := []ocr.OCRPolygon{
		{{X: 14.216674627074632, Y: 188.6105320525952}, {X: 545.6707373502786, Y: 189.24784463033632}, {X: 545.6442591593335, Y: 210.51064196349768}, {X: 14.190196436129595, Y: 209.87332938575656}},
		{{X: 11.82117517557758, Y: 221.94316135210093}, {X: 1148.3215840645264, Y: 221.7776006572521}, {X: 1148.3250293521573, Y: 245.6262903273634}, {X: 11.824620463208651, Y: 245.79185102221223}},
		{{X: 14.118145777159915, Y: 251.66820909022155}, {X: 490.02286324727487, Y: 251.67724097794436}, {X: 490.02247922195085, Y: 272.08183815796974}, {X: 14.117761751835848, Y: 272.072806270247}},
	}
	full.Text = strings.Join(lines, "\n")
	for index := range full.Lines {
		line := &full.Lines[index]
		line.Text, line.Words[0].Text, line.Words[0].Polygon = lines[index], lines[index], polygons[index]
		line.Words[0].CleanupSafe = true
	}
	fragment := geometryParagraph("p1-b5-par1", 91.01925194263458, []ocr.OCRBox{{X: 434, Y: 250, Width: 60, Height: 25}})
	fragment.Text, fragment.Lines[0].Text, fragment.Lines[0].Words[0].Text = "内保障！", "内保障！", "内保障！"
	fragment.Lines[0].Words[0].Polygon = ocr.OCRPolygon{
		{X: 434.3304935162189, Y: 250.65544212570424}, {X: 493.1246511313554, Y: 250.01567743551487},
		{X: 493.3953606171255, Y: 273.9097168248667}, {X: 434.601203001989, Y: 274.5494815150561},
	}
	fragment.Lines[0].Words[0].CleanupSafe = true
	return full, fragment
}

func TestPartialContinuationTrimsRepeatedTranslatedPhrase(t *testing.T) {
	first := geometryParagraph("first", 96, []ocr.OCRBox{{X: 10, Y: 10, Width: 190, Height: 20}})
	second := geometryParagraph("second", 95, []ocr.OCRBox{{X: 150, Y: 11, Width: 160, Height: 20}})
	first.Text, first.Lines[0].Text, first.Lines[0].Words[0].Text = "the equipment on which the engine is used", "the equipment on which the engine is used", "the equipment on which the engine is used"
	second.Text, second.Lines[0].Text, second.Lines[0].Words[0].Text = "the engine is used refer to specification", "the engine is used refer to specification", "the engine is used refer to specification"
	candidates := []renderCandidate{
		{index: 0, paragraph: first, translation: TranslatedBlock{TranslatedText: "оборудование на котором используется двигатель"}, geometry: SourceTextGeometry{Bounds: first.Box, Regions: []ocr.OCRBox{first.Box}}},
		{index: 1, paragraph: second, translation: TranslatedBlock{TranslatedText: "используется двигатель см спецификацию"}, geometry: SourceTextGeometry{Bounds: second.Box, Regions: []ocr.OCRBox{second.Box}}},
	}
	normalized := normalizeCandidateContinuations(candidates)
	if !normalized[1] || candidates[1].translation.TranslatedText != "см спецификацию" {
		t.Fatalf("candidate=%+v normalized=%v", candidates[1], normalized)
	}
	if rejected, _ := resolveSourceCollisions(candidates); len(rejected) != 0 {
		t.Fatalf("rejected=%+v", rejected)
	}
}

func TestPrepareNonRenderableParagraphDoesNotBlockTranslatedCandidate(t *testing.T) {
	paragraphs := []ocr.OCRParagraph{
		geometryParagraph("valid", 90, []ocr.OCRBox{{X: 20, Y: 20, Width: 120, Height: 20}, {X: 20, Y: 70, Width: 120, Height: 20}}),
		geometryParagraph("failed", 99, []ocr.OCRBox{{X: 45, Y: 45, Width: 70, Height: 18}}),
	}
	document := prepareGeometryDocument(t, paragraphs, []TranslatedBlock{
		{ID: "valid", TranslatedText: "Translated", Status: "translated"},
		{ID: "failed", Status: "failed"},
	})
	if len(document.Blocks) != 1 || document.Blocks[0].ID != "valid" {
		t.Fatalf("blocks=%+v skipped=%+v", document.Blocks, document.SkippedBlocks)
	}
	if len(document.SkippedBlocks) != 1 || document.SkippedBlocks[0].Reason != "translation_not_successful" {
		t.Fatalf("skipped=%+v", document.SkippedBlocks)
	}
}

func TestPrepareAxisAlignedPaddleGeometryAllowsIndependentLabels(t *testing.T) {
	left := geometryParagraph("left", 92, []ocr.OCRBox{{X: 20, Y: 18, Width: 80, Height: 18}, {X: 20, Y: 70, Width: 80, Height: 18}})
	right := geometryParagraph("right", 91, []ocr.OCRBox{{X: 40, Y: 42, Width: 70, Height: 20}})
	for lineIndex := range left.Lines {
		left.Lines[lineIndex].Words[0].GeometryLevel = "full"
		left.Lines[lineIndex].Words[0].Polygon = ocr.OCRPolygon{}
	}
	right.Lines[0].Words[0].GeometryLevel = "full"
	right.Lines[0].Words[0].Polygon = ocr.OCRPolygon{}
	document := prepareGeometryDocument(t, []ocr.OCRParagraph{left, right}, []TranslatedBlock{
		{ID: "left", TranslatedText: "Left labels", Status: "translated"},
		{ID: "right", TranslatedText: "UI", Status: "translated"},
	})
	if len(document.Blocks) != 2 {
		t.Fatalf("blocks=%+v skipped=%+v", document.Blocks, document.SkippedBlocks)
	}
}

func prepareGeometryDocument(t *testing.T, paragraphs []ocr.OCRParagraph, blocks []TranslatedBlock) RenderDocument {
	t.Helper()
	directory := t.TempDir()
	writeTestFont(t, directory)
	renderer, err := NewRenderer(directory, DefaultRenderConfig(), &fakeInpaintEngine{})
	if err != nil {
		t.Fatal(err)
	}
	defer renderer.Close()
	source := solidNRGBA(320, 130, color.NRGBA{R: 248, G: 248, B: 248, A: 255})
	for _, paragraph := range paragraphs {
		for _, line := range paragraph.Lines {
			for _, word := range line.Words {
				drawSyntheticWord(source, word.Box)
			}
		}
	}
	page := ocr.OCRPage{Image: ocr.OCRImageInfo{Width: 320, Height: 130}, Paragraphs: paragraphs, Diagnostics: ocr.OCRDiagnostics{Backend: "paddleocr"}}
	document, err := renderer.Prepare(context.Background(), source, page, TranslationDocument{Blocks: blocks})
	if err != nil {
		t.Fatal(err)
	}
	return document
}

func geometryParagraph(id string, confidence float64, boxes []ocr.OCRBox) ocr.OCRParagraph {
	paragraph := ocr.OCRParagraph{ID: id, Confidence: confidence}
	for index, box := range boxes {
		text := id
		polygon := ocr.OCRPolygon{{X: float64(box.X), Y: float64(box.Y)}, {X: float64(box.X + box.Width), Y: float64(box.Y)}, {X: float64(box.X + box.Width), Y: float64(box.Y + box.Height)}, {X: float64(box.X), Y: float64(box.Y + box.Height)}}
		word := ocr.OCRWord{ID: id, Text: text, Confidence: confidence, RecognizerConfidence: confidence, DetectorConfidence: confidence, Box: box, Polygon: polygon, Accepted: true}
		paragraph.Lines = append(paragraph.Lines, ocr.OCRLine{ID: id, Text: text, Confidence: confidence, Box: box, Words: []ocr.OCRWord{word}, Line: index + 1})
	}
	paragraph.Text = id
	lineBoxes := make([]ocr.OCRBox, 0, len(paragraph.Lines))
	for _, line := range paragraph.Lines {
		lineBoxes = append(lineBoxes, line.Box)
	}
	paragraph.Box = unionOCRBoxes(lineBoxes)
	return paragraph
}
