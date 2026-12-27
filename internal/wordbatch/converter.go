package wordbatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/sympllate/translator/internal/logger"
)

const converterTimeout = 60 * time.Second

func docConverter(executableDir string, log logger.Logger) convertDocument {
	executable := filepath.Join(executableDir, "bin", "doc2docx", "doc2docx.exe")
	return func(ctx context.Context, input *os.File) (*os.File, func(), error) {
		info, err := os.Stat(executable)
		if err != nil || !info.Mode().IsRegular() {
			return nil, nil, errors.New("DOC conversion requires bin\\doc2docx\\doc2docx.exe; reinstall the Windows distribution")
		}
		dir, err := os.MkdirTemp("", "sympllate-doc-")
		if err != nil {
			return nil, nil, errors.New("cannot create temporary DOC conversion directory")
		}
		clean := func() {
			if err := os.RemoveAll(dir); err != nil {
				log.Warnf("Word DOC conversion temporary directory cleanup failed")
			}
		}
		keep := false
		defer func() {
			if !keep {
				clean()
			}
		}()
		staged := filepath.Join(dir, "source.doc")
		if err := stageConversionInput(ctx, input, staged); err != nil {
			return nil, nil, err
		}
		output := filepath.Join(dir, "converted.docx")
		processCtx, cancel := context.WithTimeout(ctx, converterTimeout)
		defer cancel()
		command := exec.CommandContext(processCtx, executable, staged, output)
		command.Dir = dir
		command.Env = append(command.Environ(), "DOTNET_BUNDLE_EXTRACT_BASE_DIR="+filepath.Join(dir, "runtime"))
		configureConverter(command)
		err = command.Run()
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		if processCtx.Err() != nil {
			return nil, nil, fmt.Errorf("DOC conversion timed out after %s", converterTimeout)
		}
		if err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				return nil, nil, fmt.Errorf("DOC conversion failed (converter exit code %d)", exit.ExitCode())
			}
			return nil, nil, errors.New("cannot start doc2docx.exe")
		}
		result, err := os.Open(output)
		if err != nil {
			return nil, nil, errors.New("DOC converter did not produce a DOCX")
		}
		info, err = result.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maxDocxBytes {
			_ = result.Close()
			return nil, nil, errors.New("DOC converter produced an invalid or oversized DOCX")
		}
		keep = true
		return result, func() { _ = result.Close(); clean() }, nil
	}
}

func stageConversionInput(ctx context.Context, input *os.File, path string) error {
	staged, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return errors.New("cannot prepare temporary DOC input")
	}
	size, err := io.Copy(staged, io.LimitReader(contextReader{ctx, input}, maxDocBytes+1))
	closeErr := staged.Close()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil || closeErr != nil {
		return errors.New("cannot copy the selected DOC for conversion")
	}
	if size > maxDocBytes {
		return fmt.Errorf("DOC exceeds the %d MiB file limit", maxDocBytes/bytesPerMiB)
	}
	return nil
}
