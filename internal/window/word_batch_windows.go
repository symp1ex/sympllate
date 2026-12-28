//go:build windows

package window

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"unsafe"

	webview "github.com/symp1ex/go-webview2"
	"github.com/sympllate/translator/internal/app"
	"github.com/sympllate/translator/internal/clipboard"
	"github.com/sympllate/translator/internal/config"
	"github.com/sympllate/translator/internal/wordbatch"
)

type WordBatchWindow struct {
	batchWindow
	cancel context.CancelFunc
	picker sync.Mutex
}

func NewWordBatchWindow(ctx context.Context, cfg config.Config, service *app.Service, batch *wordbatch.Service, clip *clipboard.Manager, popup *Popup) *WordBatchWindow {
	ctx, cancel := context.WithCancel(ctx)
	word := &WordBatchWindow{cancel: cancel}
	word.batchWindow = batchWindow{
		cfg: cfg, service: service, clip: clip, popup: popup,
		mode: "word", title: "Batch File Translation", feature: "File translation", logLabel: "Word batch",
		bind: func(w webview.WebView, hwnd uintptr) error {
			return bindWordBatch(ctx, w, batch, func() (wordbatch.Selection, error) {
				return word.selectFiles(ctx, hwnd, batch)
			})
		},
	}
	return word
}

func (w *WordBatchWindow) Close() {
	w.cancel()
	// Let the modal Win32 loop unwind before dispatching WebView termination.
	w.picker.Lock()
	w.picker.Unlock()
	w.batchWindow.Close()
}

var (
	activeWordPickers sync.Map
	pickerGetParent   = windowUser32.NewProc("GetParent")
	wordPickerHook    = syscall.NewCallback(onWordPickerMessage)
)

func onWordPickerMessage(hwnd, message, _, param uintptr) uintptr {
	const wmInitDialog = 0x0110
	if message == wmInitDialog && param != 0 {
		var dialog openFileName
		chromeCopyMemory.Call(uintptr(unsafe.Pointer(&dialog)), param, unsafe.Sizeof(dialog))
		if value, ok := activeWordPickers.Load(dialog.owner); ok {
			parent, _, _ := pickerGetParent.Call(hwnd)
			if parent != 0 {
				value.(func(uintptr))(parent)
			}
		}
	}
	return 0
}

func (w *WordBatchWindow) selectFiles(ctx context.Context, hwnd uintptr, batch *wordbatch.Service) (wordbatch.Selection, error) {
	if !w.picker.TryLock() {
		return wordbatch.Selection{}, errors.New("the file selection dialog is already open")
	}
	defer w.picker.Unlock()
	if err := ctx.Err(); err != nil {
		return wordbatch.Selection{}, err
	}
	var stop func() bool
	activeWordPickers.Store(hwnd, func(dialog uintptr) {
		stop = context.AfterFunc(ctx, func() { chromePostMessage.Call(dialog, chromeWMClose, 0, 0) })
	})
	defer activeWordPickers.Delete(hwnd)
	paths, cancelled, err := selectBatchFilesWithHook(hwnd, "Supported files (*.doc;*.docx;*.txt;*.md)\x00*.doc;*.docx;*.txt;*.md\x00", "Select files", "batch", wordPickerHook)
	if stop != nil {
		stop()
	}
	if err != nil || cancelled {
		return wordbatch.Selection{}, err
	}
	return batch.SelectFiles(paths)
}

func bindWordBatch(ctx context.Context, w webview.WebView, service *wordbatch.Service, selectFiles func() (wordbatch.Selection, error)) error {
	bindings := []struct {
		name string
		fn   any
	}{
		{"SelectWordBatchFiles", selectFiles},
		{"StartWordBatch", func(request wordbatch.Request) (string, error) { return service.Start(ctx, request) }},
		{"GetWordBatchStatus", service.Status},
		{"CancelWordBatch", service.Cancel},
		{"OpenWordBatchResults", func(id string) error {
			directory, err := service.ResultsDirectory(id)
			if err != nil {
				return err
			}
			explorer := filepath.Join(os.Getenv("SystemRoot"), "explorer.exe")
			if !filepath.IsAbs(explorer) {
				return errors.New("Windows Explorer is unavailable")
			}
			cmd := exec.Command(explorer, directory)
			if err := cmd.Start(); err != nil {
				return errors.New("cannot open the results folder in Windows Explorer")
			}
			return cmd.Process.Release()
		}},
	}
	for _, binding := range bindings {
		if err := w.Bind(binding.name, binding.fn); err != nil {
			return fmt.Errorf("create binding %s: %w", binding.name, err)
		}
	}
	return nil
}
