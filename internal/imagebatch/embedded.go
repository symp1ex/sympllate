package imagebatch

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"

	"github.com/sympllate/translator/internal/translation"
	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"
)

// TranslateEmbedded uses the batch image pipeline without creating OCR,
// translation or debug artifacts. Nil data means the caller keeps the original.
func (s *Service) TranslateEmbedded(ctx context.Context, data []byte, extension, source, target string) (output []byte, warning string) {
	if err := s.CheckPrerequisites(); err != nil {
		return nil, "Batch Images components are unavailable"
	}
	if err := translation.ValidateLanguagePair(source, target); err != nil {
		return nil, "invalid image translation languages"
	}
	if validator, ok := s.ocr.(interface{ ValidateSource(string) error }); ok && validator.ValidateSource(source) != nil {
		return nil, "OCR does not support the source language"
	}
	prepared, err := prepareEmbedded(ctx, data, extension)
	if err != nil {
		return nil, err.Error()
	}
	page, err := s.recognizePage(ctx, prepared, "embedded"+prepared.Extension, source, "word")
	if err != nil {
		return nil, "embedded image OCR failed"
	}
	if len(page.Paragraphs) == 0 {
		return nil, ""
	}
	document, _, err := s.translatePage(ctx, prepared, page, source, target, func() {}, func(string, ...any) {})
	if err != nil {
		return nil, "embedded image translation failed"
	}
	rendered, stage, err := s.renderImage(ctx, prepared, page, document, renderObserver{stage: func(string) {}})
	if err != nil {
		return nil, "embedded image processing failed (" + stage + ")"
	}
	partial := document.Status == "partial"
	skipped := rendered.document.SkippedBlocks
	for _, block := range skipped {
		if block.Reason != renderReasonPassthrough {
			partial = true
			break
		}
	}
	if rendered.image == nil {
		if len(skipped) != 0 && !partial {
			return nil, ""
		}
		return nil, "no translated text could be rendered in the embedded image"
	}
	directory, err := os.MkdirTemp("", "sympllate-word-image-")
	if err != nil {
		return nil, "cannot create temporary image output"
	}
	defer os.RemoveAll(directory)
	destination := filepath.Join(directory, "translated"+prepared.Extension)
	if err := encodeRendered(ctx, rendered.image, destination, prepared.Extension, s.renderer.config.JPEGQuality, s.ffmpeg); err != nil {
		return nil, "cannot encode the image in its original format"
	}
	output, err = readLimitedFile(destination, translation.MaxImageBytes)
	if err != nil {
		return nil, "translated image exceeds the size limit or cannot be read"
	}
	if partial {
		warning = "embedded image was partially translated"
	} else if len(rendered.document.Warnings) != 0 {
		warning = "embedded image rendered with layout or cleanup warnings"
	}
	return output, warning
}

func prepareEmbedded(ctx context.Context, data []byte, extension string) (preparedSource, error) {
	extension = strings.ToLower(extension)
	if len(data) > translation.MaxImageBytes {
		return preparedSource{}, errors.New("embedded image exceeds the size limit")
	}
	var mediaType string
	switch extension {
	case ".png":
		mediaType = "image/png"
	case ".jpeg", ".jpg":
		mediaType = "image/jpeg"
	case ".bmp", ".tif", ".tiff", ".webp":
		// Decode untrusted embedded raster formats in process. In particular,
		// never let FFmpeg probe a DOCX part as a playlist or a URL.
		expected := strings.TrimPrefix(extension, ".")
		if expected == "tif" {
			expected = "tiff"
		}
		config, format, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil || format != expected {
			return preparedSource{}, errors.New("invalid embedded image")
		}
		if err := translation.ValidateImageDimensions(config.Width, config.Height); err != nil {
			return preparedSource{}, errors.New("embedded image exceeds the dimension limit")
		}
		decoded, _, err := image.Decode(bytes.NewReader(data))
		if err != nil {
			return preparedSource{}, errors.New("cannot decode embedded image")
		}
		var pngData bytes.Buffer
		if err := png.Encode(&contextWriter{ctx: ctx, writer: &pngData}, decoded); err != nil {
			return preparedSource{}, errors.New("cannot normalize embedded image")
		}
		prepared, err := prepareImageData(ctx, data, pngData.Bytes(), "image/png", extension)
		if err != nil {
			return preparedSource{}, errors.New("invalid normalized embedded image")
		}
		return prepared, nil
	default:
		return preparedSource{}, errors.New("unsupported embedded image format")
	}
	prepared, err := prepareImageData(ctx, data, data, mediaType, extension)
	if err != nil {
		return preparedSource{}, errors.New("invalid embedded image")
	}
	return prepared, nil
}
