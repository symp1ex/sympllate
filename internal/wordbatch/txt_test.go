package wordbatch

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sympllate/translator/internal/logger"
	"github.com/sympllate/translator/internal/translation"
)

func TestTXTEncodingsRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name, choice, bom, source, translatedPrefix string
	}{
		{"UTF-8", "", "", "café", "Tr: "},
		{"UTF-8 BOM", "auto", utf8BOM, "café", "Tr: "},
		{"explicit UTF-8 BOM", "utf-8", utf8BOM, "café", "Tr: "},
		{"UTF-16 LE BOM", "auto", utf16LEBOM, "A\x00\x3d\xd8\x00\xde\xfd\xff", "T\x00r\x00:\x00 \x00"},
		{"UTF-16 BE BOM", "auto", utf16BEBOM, "\x00A\xd8\x3d\xde\x00\xff\xfd", "\x00T\x00r\x00:\x00 "},
		{"UTF-16 LE without BOM", "utf-16le", "", "A\x00\x3d\xd8\x00\xde", "T\x00r\x00:\x00 \x00"},
		{"UTF-16 BE without BOM", "utf-16be", "", "\x00A\xd8\x3d\xde\x00", "\x00T\x00r\x00:\x00 "},
		{"Windows-1251", "windows-1251", "", "\xcf\xf0\xe8\xe2\xe5\xf2", "Tr: "},
		{"Windows-1252", "windows-1252", "", "caf\xe9", "Tr: "},
		{"CP866", "cp866", "", "\x8f\xe0\xa8\xa2\xa5\xe2", "Tr: "},
		{"KOI8-R", "koi8-r", "", "\xf0\xd2\xc9\xd7\xc5\xd4", "Tr: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := filepath.Join(t.TempDir(), "example.TXT")
			writeBytes(t, input, tc.bom+tc.source)
			worker := processor{text: translateBlocksFunc(prefixTranslation)}
			output := t.TempDir()
			name, warnings, err := worker.process(t.Context(), input, output, Request{TXTEncoding: tc.choice}, func(string) {})
			if err != nil || name != "example.txt" || len(warnings) != 0 {
				t.Fatalf("result = %q, %v, %v", name, warnings, err)
			}
			assertTXTBytes(t, filepath.Join(output, name), tc.bom+tc.translatedPrefix+tc.source)
			assertTXTBytes(t, input, tc.bom+tc.source)
		})
	}
}

func TestTXTRejectsUndecodableData(t *testing.T) {
	for _, tc := range []struct {
		name, choice, input, message string
	}{
		{"auto invalid UTF-8", "auto", "caf\xe9", "choose TXT encoding"},
		{"auto UTF-16 without BOM", "auto", "a\x00b\x00", "choose TXT encoding"},
		{"BOM conflicts with UTF-8", "utf-8", utf16LEBOM + "a\x00", "conflicts"},
		{"BOM conflicts with UTF-16 endianness", "utf-16be", utf16LEBOM + "a\x00", "conflicts"},
		{"BOM conflicts with Windows-1251", "windows-1251", utf8BOM + "word", "conflicts"},
		{"damaged UTF-8", "auto", utf8BOM + "\xc3", "invalid UTF-8"},
		{"odd UTF-16", "auto", utf16LEBOM + "a", "invalid UTF-16"},
		{"unpaired high surrogate", "utf-16le", "\x00\xd8a\x00", "invalid UTF-16"},
		{"unpaired low surrogate", "utf-16be", "\xdc\x00", "invalid UTF-16"},
		{"undefined legacy byte", "windows-1252", "\x81", "invalid byte sequence"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := filepath.Join(t.TempDir(), "broken.txt")
			writeBytes(t, input, tc.input)
			worker := processor{}
			output := t.TempDir()
			_, _, err := worker.process(t.Context(), input, output, Request{TXTEncoding: tc.choice}, func(string) {})
			if err == nil || !strings.Contains(err.Error(), tc.message) {
				t.Fatalf("error = %v, want %q", err, tc.message)
			}
			assertTXTEntries(t, output, nil)
		})
	}
}

func TestTXTPreservesLinksAndLineStructure(t *testing.T) {
	for _, newline := range []string{"\n", "\r\n"} {
		for _, finalNewline := range []bool{false, true} {
			name := map[string]string{"\n": "LF", "\r\n": "CRLF"}[newline]
			if finalNewline {
				name += " with final newline"
			}
			t.Run(name, func(t *testing.T) {
				url := "https://example.test/a(b)?q=a%20b&tag=me+you#section-2!"
				email := "first.last+tag@example.test"
				other := "www.example.test/path?x=1#part"
				lines := []string{"\t Visit (" + url + "), then email " + email + ".  ", "", "  " + other, "  Keep\t", "\t42"}
				translated := []string{"\t Tr: Visit (" + url + "), Tr: then email " + email + ".  ", "", "  " + other, "  Tr: Keep\t", "\t42"}
				if finalNewline {
					lines, translated = append(lines, ""), append(translated, "")
				}
				var seen []string
				worker := processor{text: translateBlocksFunc(func(ctx context.Context, blocks []translation.TranslationBlock) ([]translation.TranslatedTextBlock, error) {
					for _, block := range blocks {
						seen = append(seen, block.Text)
					}
					return prefixTranslation(ctx, blocks)
				})}
				input := filepath.Join(t.TempDir(), "links.txt")
				writeBytes(t, input, strings.Join(lines, newline))
				output := t.TempDir()
				name, _, err := worker.process(t.Context(), input, output, Request{}, func(string) {})
				if err != nil {
					t.Fatal(err)
				}
				if want := []string{"Visit (", "then email", "Keep"}; !reflect.DeepEqual(seen, want) {
					t.Fatalf("provider received %q, want %q", seen, want)
				}
				assertTXTBytes(t, filepath.Join(output, name), strings.Join(translated, newline))
			})
		}
	}
}

func TestTXTDoesNotTranslateEmptyOrNonlinguisticFiles(t *testing.T) {
	for _, data := range []string{"", utf8BOM, utf16LEBOM, "\r\n\t  \n42 …\thttps://example.test/x?y=1#f\r\nfirst+tag@example.test"} {
		input := filepath.Join(t.TempDir(), "empty.txt")
		writeBytes(t, input, data)
		// A nil provider makes any unexpected translation call fail the test.
		worker := processor{}
		output := t.TempDir()
		name, warnings, err := worker.process(t.Context(), input, output, Request{}, func(string) {})
		if err != nil || len(warnings) != 0 {
			t.Fatalf("warnings = %v, error = %v", warnings, err)
		}
		assertTXTBytes(t, filepath.Join(output, name), data)
	}
}

func TestTXTProviderWrappingStaysOnOriginalLine(t *testing.T) {
	worker := processor{text: translateBlocksFunc(func(_ context.Context, blocks []translation.TranslationBlock) ([]translation.TranslatedTextBlock, error) {
		return []translation.TranslatedTextBlock{{ID: blocks[0].ID, Text: "first\r\nsecond\nthird"}}, nil
	})}
	output, err := worker.translateTXT(t.Context(), " \tText\r\n", Request{})
	if err != nil || output != " \tfirst second third\r\n" {
		t.Fatalf("translation = %q, %v", output, err)
	}
}

func TestTXTSizeLimits(t *testing.T) {
	t.Run("input", func(t *testing.T) {
		input := filepath.Join(t.TempDir(), "large.txt")
		writeBytes(t, input, "")
		if err := os.Truncate(input, maxTXTBytes+1); err != nil {
			t.Fatal(err)
		}
		output := t.TempDir()
		_, _, err := (processor{}).process(t.Context(), input, output, Request{}, func(string) {})
		if err == nil || !strings.Contains(err.Error(), "input limit") {
			t.Fatalf("error = %v", err)
		}
		assertTXTEntries(t, output, nil)
	})
	t.Run("output includes BOM", func(t *testing.T) {
		input := filepath.Join(t.TempDir(), "expands.txt")
		writeBytes(t, input, utf8BOM+"word")
		worker := processor{text: translateBlocksFunc(func(_ context.Context, blocks []translation.TranslationBlock) ([]translation.TranslatedTextBlock, error) {
			return []translation.TranslatedTextBlock{{ID: blocks[0].ID, Text: strings.Repeat("a", maxTXTBytes)}}, nil
		})}
		output := t.TempDir()
		_, _, err := worker.process(t.Context(), input, output, Request{}, func(string) {})
		if !errors.Is(err, errTXTOutputLimit) {
			t.Fatalf("error = %v", err)
		}
		assertTXTEntries(t, output, nil)
	})
}

func TestTXTBatchMixedFormatsContinuesAndPreservesSources(t *testing.T) {
	dir := t.TempDir()
	firstTXT := filepath.Join(dir, "report.TXT")
	secondTXT := filepath.Join(t.TempDir(), "report.txt")
	badTXT := filepath.Join(dir, "invalid.txt")
	docx := filepath.Join(dir, "report.docx")
	doc := filepath.Join(dir, "report.doc")
	writeBytes(t, firstTXT, "\xcf\xf0\xe8\xe2\xe5\xf2")
	writeBytes(t, secondTXT, "Second")
	writeBytes(t, badTXT, utf8BOM+"selection conflicts with this BOM")
	writeFixture(t, docx, exampleParts())
	writeBytes(t, doc, "legacy")
	paths := []string{firstTXT, badTXT, doc, docx, secondTXT}
	originals := make([]string, len(paths))
	for i, path := range paths {
		originals[i] = readTXTBytes(t, path)
	}
	conversions := 0
	service := &Service{outputRoot: filepath.Join(dir, "output"), processor: processor{
		text: translateBlocksFunc(prefixTranslation),
		convert: func(_ context.Context, input *os.File) (*os.File, func(), error) {
			if input.Name() != doc {
				return nil, nil, errors.New("unexpected file in DOC converter")
			}
			conversions++
			converted, err := os.Open(docx)
			return converted, func() { _ = converted.Close() }, err
		},
	}}
	id := startTXTTestBatch(t, service, paths, "windows-1251")
	status := waitForBatch(t, service, id)
	service.Close()
	if status.State != "completed_with_errors" || status.Processed != len(paths) || conversions != 1 {
		t.Fatalf("mixed status = %+v, conversions = %d", status, conversions)
	}
	if status.Files[1].State != "failed" || !strings.Contains(status.Files[1].Error, "conflicts") {
		t.Fatalf("invalid TXT status = %+v", status.Files[1])
	}
	for index, want := range []string{"report.txt", "", "report.docx", "report_2.docx", "report_2.txt"} {
		if status.Files[index].Output != want {
			t.Fatalf("file %d output = %q, want %q", index, status.Files[index].Output, want)
		}
		assertTXTBytes(t, paths[index], originals[index])
	}
	results, err := service.ResultsDirectory(id)
	if err != nil {
		t.Fatal(err)
	}
	assertTXTEntries(t, results, []string{"report.docx", "report.txt", "report_2.docx", "report_2.txt"})
	assertTXTBytes(t, filepath.Join(results, "report.txt"), "Tr: \xcf\xf0\xe8\xe2\xe5\xf2")
	assertTXTBytes(t, filepath.Join(results, "report_2.txt"), "Tr: Second")
	for _, name := range []string{"report.docx", "report_2.docx"} {
		if !strings.Contains(readFixture(t, filepath.Join(results, name))["word/document.xml"], "Tr: ") {
			t.Errorf("%s has no translated text", name)
		}
	}
}

func TestTXTLogsFileStagesAndUTF8FallbackWithoutSensitiveData(t *testing.T) {
	dir := t.TempDir()
	missing, invalid := filepath.Join(dir, "missing-private.txt"), filepath.Join(dir, "invalid-private.txt")
	failure, fallback := filepath.Join(dir, "failed-private.txt"), filepath.Join(dir, "fallback-private.txt")
	writeBytes(t, invalid, utf8BOM+"private text")
	writeBytes(t, failure, "Untranslatable private text https://example.test/?secret=a#private")
	writeBytes(t, fallback, "caf\xe9")
	var logs bytes.Buffer
	service := &Service{outputRoot: filepath.Join(dir, "output"), log: logger.Logger{Logger: slog.New(slog.NewTextHandler(&logs, nil))},
		processor: processor{text: translateBlocksFunc(func(_ context.Context, blocks []translation.TranslationBlock) ([]translation.TranslatedTextBlock, error) {
			if blocks[0].Text != "café" {
				return nil, errors.New("private model response echoed https://example.test/?secret=a#private")
			}
			return []translation.TranslatedTextBlock{{ID: blocks[0].ID, Text: "кофе"}}, nil
		})},
	}
	id := startTXTTestBatch(t, service, []string{missing, invalid, failure, fallback}, "windows-1252")
	status := waitForBatch(t, service, id)
	service.Close()
	for _, file := range status.Files[:3] {
		if file.State != "failed" || file.Error == "" || file.Output != "" || strings.Contains(file.Error, "private") {
			t.Fatalf("file error was not isolated or sanitized: %+v", file)
		}
	}
	file := status.Files[3]
	if file.State != "completed" || len(file.Warnings) != 1 || !strings.Contains(file.Warnings[0], "UTF-8") {
		t.Fatalf("fallback status = %+v", file)
	}
	results, err := service.ResultsDirectory(id)
	if err != nil {
		t.Fatal(err)
	}
	assertTXTBytes(t, filepath.Join(results, file.Output), "кофе")
	assertTXTBytes(t, fallback, "caf\xe9")
	for _, message := range []string{"Word batch started", "Word batch finished", "stage=read", "stage=decode", "stage=translate", "TXT saved as UTF-8"} {
		if strings.Count(logs.String(), message) != 1 {
			t.Errorf("expected one %q entry in:\n%s", message, &logs)
		}
	}
	for _, secret := range []string{"private", "кофе", "café", "example.test"} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("the log contains %q", secret)
		}
	}
}

func TestTXTBatchCancellationKeepsPublishedFiles(t *testing.T) {
	dir := t.TempDir()
	first := filepath.Join(dir, "first.txt")
	second := filepath.Join(dir, "second.txt")
	writeBytes(t, first, "")
	writeBytes(t, second, "Block this translation")
	entered := make(chan struct{})
	var logs bytes.Buffer
	service := &Service{outputRoot: filepath.Join(dir, "output"), log: logger.Logger{Logger: slog.New(slog.NewTextHandler(&logs, nil))},
		processor: processor{text: translateBlocksFunc(func(ctx context.Context, _ []translation.TranslationBlock) ([]translation.TranslatedTextBlock, error) {
			close(entered)
			<-ctx.Done()
			return nil, ctx.Err()
		})},
	}
	id := startTXTTestBatch(t, service, []string{first, second}, "")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("second file never reached the provider")
	}
	if err := service.Cancel(id); err != nil {
		t.Fatal(err)
	}
	status := waitForBatch(t, service, id)
	service.Close()
	if status.State != "cancelled" || status.Processed != 1 || status.Files[1].State != "cancelled" {
		t.Fatalf("cancelled status = %+v", status)
	}
	results, err := service.ResultsDirectory(id)
	if err != nil {
		t.Fatal(err)
	}
	assertTXTEntries(t, results, []string{"first.txt"})
	if strings.Count(logs.String(), "state=cancelled") != 1 {
		t.Fatalf("missing cancellation log: %s", &logs)
	}
}

func TestTXTCancellationBeforeReadAndBeforePublication(t *testing.T) {
	for _, stage := range []string{"read", "save"} {
		t.Run(stage, func(t *testing.T) {
			input := filepath.Join(t.TempDir(), "cancel.txt")
			writeBytes(t, input, " ")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			directory := t.TempDir()
			_, _, err := (processor{}).process(ctx, input, directory, Request{}, func(active string) {
				if active == stage {
					cancel()
				}
			})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("error = %v", err)
			}
			assertTXTEntries(t, directory, nil)
		})
	}
	t.Run("during temporary write", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		directory := t.TempDir()
		_, err := publish(ctx, directory, "cancel.txt", ".txt", func(writer io.Writer) error {
			_, err := io.WriteString(writer, "partial data")
			cancel()
			return err
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v", err)
		}
		assertTXTEntries(t, directory, nil)
	})
}

func startTXTTestBatch(t *testing.T, service *Service, paths []string, encoding string) string {
	t.Helper()
	t.Cleanup(service.Close)
	selection, err := service.SelectFiles(paths)
	if err != nil {
		t.Fatal(err)
	}
	id, err := service.Start(t.Context(), Request{SelectionID: selection.ID, Source: "en", Target: "es", TXTEncoding: encoding})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func assertTXTEntries(t *testing.T, directory string, want []string) {
	t.Helper()
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("directory entries = %v, want %v", names, want)
	}
}

func readTXTBytes(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func assertTXTBytes(t *testing.T, path, want string) {
	t.Helper()
	if actual := readTXTBytes(t, path); actual != want {
		t.Fatalf("%s = %q, want %q", path, actual, want)
	}
}
