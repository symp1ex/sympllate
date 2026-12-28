package wordbatch

import (
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sympllate/translator/internal/logger"
	"github.com/sympllate/translator/internal/translation"
)

const maxSelectionFiles = 100

type Selection struct {
	ID    string   `json:"id"`
	Files []string `json:"files"`
}

type Request struct {
	SelectionID     string `json:"selectionId"`
	Source          string `json:"source"`
	Target          string `json:"target"`
	TranslateImages bool   `json:"translateImages"`
	TXTEncoding     string `json:"txtEncoding,omitempty"`
}

type FileStatus struct {
	Name     string   `json:"name"`
	State    string   `json:"state"`
	Stage    string   `json:"stage,omitempty"`
	Output   string   `json:"output,omitempty"`
	Error    string   `json:"error,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

type Status struct {
	ID        string       `json:"id"`
	State     string       `json:"state"`
	Processed int          `json:"processed"`
	Files     []FileStatus `json:"files"`
}

type Service struct {
	outputRoot string
	processor  processor
	log        logger.Logger

	mu        sync.Mutex
	closed    bool
	selection Selection
	paths     []string
	job       Status
	directory string
	cancel    context.CancelFunc
	wg        sync.WaitGroup
}

func NewService(executableDir string, completer translation.RawCompleter, maxInputCharacters int, image translateImage, log logger.Logger) (*Service, error) {
	text, err := translation.NewStructuredTranslator(completer, maxInputCharacters)
	if err != nil {
		return nil, err
	}
	return &Service{
		outputRoot: filepath.Join(executableDir, "_output"),
		processor:  processor{text: text, image: image, convert: docConverter(executableDir, log)},
		log:        log,
	}, nil
}

func (s *Service) SelectFiles(paths []string) (Selection, error) {
	if len(paths) == 0 {
		return Selection{}, nil
	}
	if len(paths) > maxSelectionFiles {
		return Selection{}, errors.New("select up to 100 files at a time")
	}
	selection := Selection{ID: rand.Text(), Files: make([]string, 0, len(paths))}
	cleaned := make([]string, 0, len(paths))
	seen := make(map[string]bool)
	for _, name := range paths {
		ext := strings.ToLower(filepath.Ext(name))
		if !filepath.IsAbs(name) || (ext != ".doc" && ext != ".docx" && ext != ".txt" && ext != ".md") {
			return Selection{}, errors.New("select files with the .doc, .docx, .txt, or .md extension")
		}
		name = filepath.Clean(name)
		key := strings.ToLower(name)
		if !seen[key] {
			seen[key] = true
			cleaned = append(cleaned, name)
			selection.Files = append(selection.Files, filepath.Base(name))
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Selection{}, errors.New("file translation service is shutting down")
	}
	s.selection, s.paths = selection, cleaned
	return selection, nil
}

func (s *Service) Start(ctx context.Context, request Request) (string, error) {
	if err := translation.ValidateLanguagePair(request.Source, request.Target); err != nil {
		return "", err
	}
	if strings.EqualFold(request.Source, "auto") {
		return "", errors.New("select a source language for file translation")
	}
	if request.TXTEncoding == "" {
		request.TXTEncoding = "auto"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || ctx.Err() != nil {
		return "", errors.New("file translation service is shutting down")
	}
	if s.cancel != nil {
		return "", errors.New("another file batch is already running")
	}
	if request.SelectionID == "" || request.SelectionID != s.selection.ID {
		return "", errors.New("select files before starting the batch")
	}
	if request.TXTEncoding != "auto" && request.TXTEncoding != "utf-8" && txtCodec(request.TXTEncoding) == nil {
		for _, name := range s.paths {
			if strings.EqualFold(filepath.Ext(name), ".txt") {
				return "", errors.New("select a supported TXT encoding")
			}
		}
		request.TXTEncoding = "auto"
	}
	id := "word-" + rand.Text()
	job := Status{ID: id, State: "processing", Files: make([]FileStatus, len(s.paths))}
	for i, name := range s.selection.Files {
		job.Files[i] = FileStatus{Name: name, State: "pending"}
	}
	paths := s.paths
	s.selection, s.paths = Selection{}, nil
	ctx, cancel := context.WithCancel(ctx)
	s.job, s.cancel, s.directory = job, cancel, ""
	s.wg.Add(1)
	s.log.Infof("Word batch started: id=%s files=%d source=%s target=%s images=%t txt_encoding=%s", id, len(paths), request.Source, request.Target, request.TranslateImages, request.TXTEncoding)
	go s.run(ctx, id, request, paths)
	return id, nil
}

func (s *Service) Status(id string) (Status, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id == "" || id != s.job.ID {
		return Status{}, errors.New("file batch was not found")
	}
	status := s.job
	status.Files = append([]FileStatus(nil), s.job.Files...)
	return status, nil
}

func (s *Service) Cancel(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id == "" || id != s.job.ID {
		return errors.New("file batch was not found")
	}
	if s.cancel != nil {
		s.cancel()
	}
	return nil
}

func (s *Service) ResultsDirectory(id string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if id == "" || id != s.job.ID || s.directory == "" {
		return "", errors.New("no translated files are available")
	}
	for _, file := range s.job.Files {
		if file.Output != "" {
			return s.directory, nil
		}
	}
	return "", errors.New("no translated files are available")
}

func (s *Service) Close() {
	s.mu.Lock()
	s.closed = true
	if s.cancel != nil {
		s.cancel()
	}
	s.mu.Unlock()
	s.wg.Wait()
}

func (s *Service) run(ctx context.Context, id string, request Request, paths []string) {
	defer s.wg.Done()
	started := time.Now()
	directory, dirErr := s.makeOutputDirectory(id)
	if dirErr != nil {
		s.log.Warnf("Word batch output directory failed: id=%s error=%v", id, dirErr)
	}
	s.mu.Lock()
	s.directory = directory
	s.mu.Unlock()

	failures, outputs := 0, 0
	for i, input := range paths {
		if ctx.Err() != nil {
			break
		}
		stage := "save"
		var output string
		var warnings []string
		err := dirErr
		if err == nil {
			output, warnings, err = s.processor.process(ctx, input, directory, request, func(value string) {
				stage = value
				s.mu.Lock()
				s.job.Files[i].State, s.job.Files[i].Stage = "processing", value
				s.mu.Unlock()
			})
		}
		if err != nil && ctx.Err() != nil {
			break
		}
		s.mu.Lock()
		file := &s.job.Files[i]
		file.Stage = ""
		if err != nil {
			file.State, file.Error = "failed", err.Error()
			failures++
		} else {
			file.State, file.Output, file.Warnings = "completed", output, warnings
			outputs++
		}
		s.job.Processed++
		s.mu.Unlock()
		if err != nil && dirErr == nil {
			s.log.Warnf("Word batch file failed: id=%s index=%d stage=%s error=%v", id, i+1, stage, err)
		}
		if len(warnings) > 0 {
			switch strings.ToLower(filepath.Ext(input)) {
			case ".txt":
				s.log.Warnf("Word batch TXT saved as UTF-8: id=%s index=%d", id, i+1)
			case ".md":
				s.log.Warnf("Word batch Markdown warnings: id=%s index=%d warnings=%v", id, i+1, warnings)
			default:
				s.log.Warnf("Word batch image warnings: id=%s index=%d warnings=%v", id, i+1, warnings)
			}
		}
	}
	if outputs == 0 && directory != "" {
		if err := os.Remove(directory); err != nil {
			s.log.Warnf("Word batch empty output directory cleanup failed: id=%s", id)
		}
	}
	s.mu.Lock()
	state := "completed"
	switch {
	case s.job.Processed != len(paths):
		state = "cancelled"
		for i := range s.job.Files {
			file := &s.job.Files[i]
			if file.State == "pending" || file.State == "processing" {
				file.State, file.Stage = "cancelled", ""
			}
		}
	case failures > 0:
		state = "completed_with_errors"
	}
	s.job.State = state
	s.cancel()
	s.cancel = nil
	s.mu.Unlock()
	s.log.Infof("Word batch finished: id=%s state=%s outputs=%d failures=%d duration=%s", id, state, outputs, failures, time.Since(started))
}

func (s *Service) makeOutputDirectory(id string) (string, error) {
	if err := os.MkdirAll(s.outputRoot, 0o755); err != nil {
		return "", errors.New("cannot create the results folder next to the application")
	}
	directory := filepath.Join(s.outputRoot, id)
	if err := os.Mkdir(directory, 0o700); err != nil {
		return "", errors.New("cannot create the file batch results folder")
	}
	return directory, nil
}
