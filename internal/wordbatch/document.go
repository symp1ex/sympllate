package wordbatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/sympllate/translator/internal/translation"
)

type blockTranslator interface {
	Translate(context.Context, string, string, []translation.TranslationBlock) ([]translation.TranslatedTextBlock, int, error)
}

type translateImage func(ctx context.Context, data []byte, extension, source, target string) (output []byte, warning string)
type convertDocument func(ctx context.Context, input *os.File) (converted *os.File, cleanup func(), err error)

type processor struct {
	text    blockTranslator
	image   translateImage
	convert convertDocument
}

func (p processor) process(ctx context.Context, input, directory string, request Request, stage func(string)) (string, []string, error) {
	stage("read")
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	file, err := os.Open(input)
	if err != nil {
		return "", nil, errors.New("cannot open the selected file")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", nil, errors.New("the selected path must be a regular file")
	}
	switch strings.ToLower(filepath.Ext(input)) {
	case ".md":
		return p.processMarkdown(ctx, file, info.Size(), directory, request, stage)
	case ".txt":
		return p.processTXT(ctx, file, info.Size(), directory, request, stage)
	case ".doc":
		stage("convert")
		if info.Size() > maxDocBytes {
			return "", nil, fmt.Errorf("DOC exceeds the %d MiB file limit", maxDocBytes/bytesPerMiB)
		}
		converted, cleanup, err := p.convert(ctx, file)
		if err != nil {
			return "", nil, err
		}
		defer cleanup()
		file = converted
		stage("read")
	}

	pkg, err := readPackage(ctx, file)
	if err != nil {
		return "", nil, err
	}
	replacements, images, warnings, err := p.translateStories(ctx, pkg, request, stage)
	if err != nil {
		return "", nil, err
	}
	if request.TranslateImages && len(images) != 0 {
		stage("images")
		warnings, err = p.translateImages(ctx, pkg, request, images, replacements, warnings)
		if err != nil {
			return "", nil, err
		}
	}
	stage("save")
	name, err := publish(ctx, directory, filepath.Base(input), ".docx", func(file io.Writer) error {
		if err := pkg.write(ctx, &limitedOutput{file: file, remaining: maxDocxBytes}, replacements); err != nil {
			return errors.New("cannot assemble translated DOCX within the output limits")
		}
		return nil
	})
	if err != nil {
		return "", nil, err
	}
	return name, warnings, nil
}

func (p processor) translateStories(ctx context.Context, pkg *documentPackage, request Request, stage func(string)) (map[string][]byte, []string, []string, error) {
	mainRels, err := pkg.relationships(ctx, pkg.main)
	if err != nil {
		return nil, nil, nil, err
	}
	stories := []story{{part: pkg.main, root: "document"}}
	seen := map[string]bool{pkg.main: true}
	for _, rel := range mainRels {
		var root string
		switch {
		case rel.is("header"):
			root = "hdr"
		case rel.is("footer"):
			root = "ftr"
		case rel.is("footnotes"):
			root = "footnotes"
		case rel.is("endnotes"):
			root = "endnotes"
		default:
			continue
		}
		target, ok := rel.part(pkg.main)
		if !ok || pkg.entries[target] == nil {
			return nil, nil, nil, errors.New("invalid DOCX story relationship")
		}
		if !seen[target] {
			seen[target] = true
			stories = append(stories, story{part: target, root: root})
		}
	}
	replacements := make(map[string][]byte)
	images := make(map[string]bool)
	var warnings []string
	totalBlocks := 0
	size := pkg.size
	for i := range stories {
		story := &stories[i]
		stage("read")
		story.data, err = pkg.readXML(ctx, story.part, maxStoryBytes)
		if err != nil {
			return nil, nil, nil, err
		}
		if err := story.parse(ctx, i+1, request.TranslateImages); err != nil {
			return nil, nil, nil, err
		}
		totalBlocks += len(story.blocks)
		if totalBlocks > maxTextBlocks {
			return nil, nil, nil, errors.New("document contains too many text blocks")
		}
		if len(story.blocks) != 0 {
			stage("translate")
			output, err := p.translateStory(ctx, story, request)
			if err != nil {
				return nil, nil, nil, err
			}
			size += int64(len(output)) - int64(pkg.entries[story.part].UncompressedSize64)
			if size > maxExpandedBytes {
				return nil, nil, nil, errors.New("translated DOCX exceeds the unpacked size limit")
			}
			replacements[story.part] = output
		}
		if len(story.imageIDs) > 0 {
			rels := mainRels
			if story.part != pkg.main {
				rels, err = pkg.relationships(ctx, story.part)
				if err != nil {
					return nil, nil, nil, err
				}
			}
			if missing := collectImages(pkg, story, rels, images); missing > 0 {
				warnings = append(warnings, fmt.Sprintf("%d embedded image references could not be resolved", missing))
			}
		}
		story.data, story.blocks, story.imageIDs = nil, nil, nil
	}
	names := make([]string, 0, len(images))
	for name := range images {
		names = append(names, name)
	}
	sort.Strings(names)
	return replacements, names, warnings, nil
}

func (p processor) translateStory(ctx context.Context, story *story, request Request) ([]byte, error) {
	blocks := make([]translation.TranslationBlock, 0, len(story.blocks))
	for _, block := range story.blocks {
		blocks = append(blocks, block.TranslationBlock)
	}
	results, _, err := p.text.Translate(ctx, request.Source, request.Target, blocks)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Provider errors can contain excerpts of its input or response.
		return nil, errors.New("the translation provider could not translate the document text")
	}
	if len(results) != len(blocks) {
		return nil, errors.New("the translation provider did not return all document text blocks")
	}
	translated := make(map[string]string, len(results))
	for _, result := range results {
		translated[result.ID] = result.Text
	}
	return story.write(ctx, translated)
}

func collectImages(pkg *documentPackage, story *story, rels []relationship, images map[string]bool) int {
	missing := len(story.imageIDs)
	for _, rel := range rels {
		if !story.imageIDs[rel.ID] || !rel.is("image") {
			continue
		}
		if rel.Mode == "External" {
			missing--
			continue
		}
		if name, ok := rel.part(story.part); ok && pkg.entries[name] != nil {
			images[name] = true
			missing--
		}
	}
	return missing
}

func (p processor) translateImages(ctx context.Context, pkg *documentPackage, request Request, names []string, replacements map[string][]byte, warnings []string) ([]string, error) {
	if p.image == nil {
		return append(warnings, "Batch Images components are unavailable; embedded images were kept"), nil
	}
	counts := make(map[string]int)
	size := pkg.size
	for name, data := range replacements {
		size += int64(len(data)) - int64(pkg.entries[name].UncompressedSize64)
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		data, err := pkg.readPart(ctx, name, translation.MaxImageBytes)
		if err != nil {
			counts["embedded image is unreadable or exceeds the size limit"]++
			continue
		}
		output, warning := p.image(ctx, data, path.Ext(name), request.Source, request.Target)
		if warning != "" {
			counts[warning]++
		}
		if len(output) != 0 {
			delta := int64(len(output)) - int64(len(data))
			if size+delta > maxExpandedBytes {
				counts["translated image would exceed the DOCX size limit"]++
				continue
			}
			size += delta
			replacements[name] = output
		}
	}
	reasons := make([]string, 0, len(counts))
	for reason := range counts {
		reasons = append(reasons, reason)
	}
	sort.Strings(reasons)
	for _, reason := range reasons {
		warnings = append(warnings, fmt.Sprintf("%s (%d)", reason, counts[reason]))
	}
	return warnings, ctx.Err()
}

func publish(ctx context.Context, directory, sourceName, extension string, write func(io.Writer) error) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	format := strings.ToUpper(extension[1:])
	file, err := os.CreateTemp(directory, ".word-*.tmp")
	if err != nil {
		return "", fmt.Errorf("cannot create temporary %s output", format)
	}
	defer os.Remove(file.Name())
	defer file.Close()
	writeErr := write(file)
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if writeErr != nil {
		return "", writeErr
	}
	if err := file.Sync(); err != nil {
		return "", fmt.Errorf("cannot flush translated %s", format)
	}
	if err := file.Close(); err != nil {
		return "", fmt.Errorf("cannot close translated %s", format)
	}
	stem := strings.TrimSuffix(sourceName, filepath.Ext(sourceName))
	for suffix := 1; suffix <= maxSelectionFiles*2; suffix++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		name := stem + extension
		if suffix > 1 {
			name = fmt.Sprintf("%s_%d%s", stem, suffix, extension)
		}
		err = commitFile(file.Name(), filepath.Join(directory, name))
		if err == nil {
			return name, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", fmt.Errorf("cannot publish translated %s; check the output directory", format)
		}
	}
	return "", fmt.Errorf("no unused name for translated %s", format)
}

type limitedOutput struct {
	file      io.Writer
	remaining int
}

func (w *limitedOutput) Write(data []byte) (int, error) {
	if len(data) > w.remaining {
		return 0, errors.New("DOCX exceeds the output size limit")
	}
	count, err := w.file.Write(data)
	w.remaining -= count
	return count, err
}
