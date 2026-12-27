package imagebatch

import (
	"context"
	"errors"
	"image"
	"strings"
	"time"

	"github.com/sympllate/translator/internal/ocr"
	"github.com/sympllate/translator/internal/translation"
)

func (s *Service) recognizePage(ctx context.Context, prepared preparedSource, name, source, mode string) (ocr.OCRPage, error) {
	page, err := s.ocr.RecognizeStructured(ocr.WithInvocationMode(ctx, mode), prepared.Validated, source)
	page.SourceFile = name
	return page, err
}

func (s *Service) translatePage(ctx context.Context, prepared preparedSource, page ocr.OCRPage, source, target string,
	startTranslation func(), logf func(string, ...any)) (TranslationDocument, int, error) {
	blocks := make([]translation.TranslationBlock, 0, len(page.Paragraphs))
	controlLines := make(map[string][]ocr.OCRLine)
	var controlEdges structuralEdgeMap
	transform, transformErr := NewCoordinateTransform(prepared.Image.Bounds().Dx(), prepared.Image.Bounds().Dy(), page.Image.Width, page.Image.Height)
	paddle := transformErr == nil && strings.Contains(strings.ToLower(page.Diagnostics.Backend), "paddle")
	for _, paragraph := range page.Paragraphs {
		if paddle && len(paragraph.Lines) == 3 {
			if controlEdges.width == 0 {
				controlEdges = newStructuralEdgeMap(prepared.Image)
			}
			if len(mixedControlLines(controlEdges, prepared.Image, paragraph, transform)) > 0 {
				controlLines[paragraph.ID] = paragraph.Lines
				for _, line := range paragraph.Lines {
					blocks = append(blocks, translation.TranslationBlock{ID: line.ID, Text: line.Text})
				}
				logf("image batch translation split control lines: id=%s name=%s block=%s lines=%d", paragraph.ID, len(paragraph.Lines))
				continue
			}
		}
		lines := make([]string, 0, len(paragraph.Lines))
		for _, line := range paragraph.Lines {
			lines = append(lines, line.Text)
		}
		blocks = append(blocks, translation.TranslationBlock{ID: paragraph.ID, Text: paragraph.Text, Lines: lines})
	}
	startTranslation()
	translated, chunks, err := s.translator.Translate(ctx, source, target, blocks)
	failedTranslationIDs := make(map[string]struct{})
	var partialErr *translation.PartialTranslationError
	if errors.As(err, &partialErr) {
		for _, id := range partialErr.FailedBlockIDs {
			failedTranslationIDs[id] = struct{}{}
		}
		err = nil
	}
	var protocolErr *translation.ProtocolError
	if errors.As(err, &protocolErr) {
		translated, chunks, failedTranslationIDs, err = s.translateBlocksIndividually(ctx, source, target, blocks)
	}
	if err != nil {
		return TranslationDocument{}, chunks, err
	}
	translatedByID := make(map[string]translation.TranslatedTextBlock, len(translated))
	for _, block := range translated {
		translatedByID[block.ID] = block
	}
	documentStatus := "translated"
	if len(failedTranslationIDs) > 0 {
		documentStatus = "partial"
	}
	document := TranslationDocument{SchemaVersion: SchemaVersion, SourceFile: page.SourceFile, Source: source, Target: target, Status: documentStatus, Blocks: make([]TranslatedBlock, 0, len(page.Paragraphs))}
	for _, paragraph := range page.Paragraphs {
		translatedBlock, translatedOK := translatedByID[paragraph.ID]
		if lines := controlLines[paragraph.ID]; len(lines) > 0 {
			translatedBlock, translatedOK = assembleControlTranslation(paragraph.ID, lines, translatedByID)
			if !translatedOK {
				document.Status = "partial"
				logf("image batch translation control mapping incomplete: id=%s name=%s block=%s", paragraph.ID)
			}
		}
		blockStatus := "translated"
		if !translatedOK || strings.TrimSpace(translatedBlock.Text) == "" {
			blockStatus = "failed"
		}
		outputBlock := TranslatedBlock{ID: paragraph.ID, SourceText: paragraph.Text, TranslatedText: translatedBlock.Text, Confidence: paragraph.Confidence, Box: paragraph.Box, Status: blockStatus}
		for _, part := range translatedBlock.Parts {
			outputBlock.Parts = append(outputBlock.Parts, TranslatedPart{ID: part.ID, SourceText: part.SourceText, TranslatedText: part.TranslatedText})
		}
		document.Blocks = append(document.Blocks, outputBlock)
	}
	return document, chunks, nil
}

type renderObserver struct {
	stage   func(string)
	layout  func(RenderDocument, time.Time)
	cleanup func(RenderDocument, CleanupStats, time.Time)
	debug   bool
}

type renderedImage struct {
	image, debugImage *image.NRGBA
	document          RenderDocument
	cleanup           CleanupStats
	cleaned           bool
	duration          time.Duration
	started           time.Time
}

func (s *Service) renderImage(ctx context.Context, prepared preparedSource, page ocr.OCRPage, document TranslationDocument, observer renderObserver) (result renderedImage, stage string, err error) {
	stage = "layout_text"
	observer.stage(stage)
	// The renderer caches font faces, which cannot be used concurrently.
	select {
	case s.renderGate <- struct{}{}:
		defer func() { <-s.renderGate }()
	case <-ctx.Done():
		return result, stage, ctx.Err()
	}
	started := s.now()
	result.document, err = s.renderer.Prepare(ctx, prepared.Image, page, document)
	if err != nil {
		if !errors.Is(err, context.Canceled) && strings.Contains(err.Error(), "шрифт") {
			stage = "load_font"
		}
		return result, stage, err
	}
	if observer.layout != nil {
		observer.layout(result.document, started)
	}
	if len(result.document.Blocks) == 0 {
		return result, "", nil
	}

	stage = "clean_background"
	observer.stage(stage)
	started = s.now()
	var cleaned *image.NRGBA
	cleaned, result.document, result.cleanup, err = s.renderer.Clean(ctx, prepared.Image, result.document)
	if err != nil {
		return result, stage, err
	}
	result.cleaned = true
	if observer.cleanup != nil {
		observer.cleanup(result.document, result.cleanup, started)
	}
	if len(result.document.Blocks) == 0 {
		return result, "", nil
	}

	if observer.debug {
		result.debugImage = cloneNRGBA(cleaned)
	}
	stage = "render_text"
	observer.stage(stage)
	started = s.now()
	result.started = started
	if err := s.renderer.Draw(ctx, cleaned, result.document); err != nil {
		return result, stage, err
	}
	markDocumentRendered(&result.document)
	result.image = cleaned
	result.duration = s.now().Sub(started)
	return result, "", nil
}

func assembleControlTranslation(id string, lines []ocr.OCRLine, byID map[string]translation.TranslatedTextBlock) (translation.TranslatedTextBlock, bool) {
	block := translation.TranslatedTextBlock{ID: id}
	texts := make([]string, 0, len(lines))
	for _, line := range lines {
		part, ok := byID[line.ID]
		if !ok || len(nonEmptyTextLines(part.Text)) != 1 {
			return translation.TranslatedTextBlock{}, false
		}
		texts = append(texts, strings.TrimSpace(part.Text))
		block.Parts = append(block.Parts, translation.TranslatedTextPart{ID: line.ID, SourceText: line.Text, TranslatedText: part.Text})
	}
	block.Text = strings.Join(texts, "\n")
	return block, true
}

func markDocumentRendered(document *RenderDocument) {
	for index := range document.Blocks {
		document.Blocks[index].Status = "rendered"
		appendBlockFate(document, document.Blocks[index].ID, BlockFateEvent{Stage: "render", Decision: "rendered"})
	}
}

func (s *Service) translateBlocksIndividually(ctx context.Context, source, target string, blocks []translation.TranslationBlock) ([]translation.TranslatedTextBlock, int, map[string]struct{}, error) {
	translated := make([]translation.TranslatedTextBlock, 0, len(blocks))
	failed := make(map[string]struct{})
	totalChunks := 0
	for _, block := range blocks {
		if err := ctx.Err(); err != nil {
			return nil, totalChunks, failed, err
		}
		result, chunks, err := s.translator.Translate(ctx, source, target, []translation.TranslationBlock{block})
		totalChunks += chunks
		if err == nil {
			translated = append(translated, result...)
			continue
		}
		var completionErr *translation.CompletionError
		if errors.As(err, &completionErr) || errors.Is(err, context.Canceled) {
			return nil, totalChunks, failed, err
		}
		failed[block.ID] = struct{}{}
	}
	return translated, totalChunks, failed, nil
}
