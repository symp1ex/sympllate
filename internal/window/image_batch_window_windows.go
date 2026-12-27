//go:build windows

package window

import (
	"errors"
	"runtime"
	"sync"

	webview "github.com/symp1ex/go-webview2"
	"github.com/sympllate/translator/internal/app"
	"github.com/sympllate/translator/internal/clipboard"
	"github.com/sympllate/translator/internal/config"
	"github.com/sympllate/translator/internal/imagebatch"
	"github.com/sympllate/translator/internal/logger"
	"github.com/sympllate/translator/internal/webassets"
)

const (
	batchWindowWidth  = 720
	batchWindowHeight = 540
)

type ImageBatchWindow struct{ batchWindow }

type batchWindow struct {
	cfg     config.Config
	service *app.Service
	clip    *clipboard.Manager
	popup   *Popup

	mode, title, feature, logLabel string
	bind                           func(webview.WebView, uintptr) error
	preflight                      func() error

	mu   sync.RWMutex
	w    webview.WebView
	hwnd uintptr
	done chan struct{}
}

func NewImageBatchWindow(cfg config.Config, service *app.Service, batch *imagebatch.Service, clip *clipboard.Manager, popup *Popup) *ImageBatchWindow {
	return &ImageBatchWindow{batchWindow{
		cfg: cfg, service: service, clip: clip, popup: popup,
		mode: "batch", title: "Batch Image Translation", feature: "Batch Images", logLabel: "image batch",
		bind:      func(w webview.WebView, hwnd uintptr) error { return bindImageBatch(w, hwnd, batch) },
		preflight: batch.CheckPrerequisites,
	}}
}

func (b *batchWindow) Start() error {
	ready := make(chan error, 1)
	b.mu.Lock()
	b.done = make(chan struct{})
	b.mu.Unlock()
	go b.run(ready)
	return <-ready
}

func (b *batchWindow) run(ready chan<- error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(b.done)
	w := webview.NewWithOptions(webview.WebViewOptions{
		AutoFocus: true,
		WindowOptions: webview.WindowOptions{
			Title: b.title, Width: batchWindowWidth, Height: batchWindowHeight, Center: true,
		},
	})
	if w == nil {
		ready <- errors.New("failed to create " + b.logLabel + " WebView2 window")
		return
	}
	hwnd := uintptr(w.Window())
	if hwnd == 0 {
		w.Destroy()
		ready <- errors.New("the " + b.logLabel + " WebView2 window did not provide an HWND")
		return
	}
	b.mu.Lock()
	b.w, b.hwnd = w, hwnd
	b.mu.Unlock()
	icons, err := setTaskbarIcon(hwnd)
	if err != nil {
		logger.Sympllate.Warnf("%s window taskbar icon was not set: %v", b.logLabel, err)
	}
	defer func() {
		b.mu.Lock()
		b.w, b.hwnd = nil, 0
		b.mu.Unlock()
		w.Destroy()
		icons.destroy()
	}()
	if err := bindCommon(w, b.mode, b.cfg, b.service, b.clip, b.popup, b.Hide); err != nil {
		ready <- err
		return
	}
	if err := b.bind(w, hwnd); err != nil {
		ready <- err
		return
	}
	if err := applyWindowChrome(w, 520, 380, b.Hide); err != nil {
		ready <- err
		return
	}
	showWindow.Call(hwnd, swHide)
	if err := webassets.Register(w); err != nil {
		ready <- err
		return
	}
	indexURL, err := webassets.IndexURL()
	if err != nil {
		ready <- err
		return
	}
	w.Navigate(indexURL)
	ready <- nil
	w.Run()
}

func (b *batchWindow) Open() error {
	if b.preflight != nil {
		if err := b.preflight(); err != nil {
			return err
		}
	}
	b.mu.RLock()
	hwnd := b.hwnd
	b.mu.RUnlock()
	if hwnd == 0 {
		return errors.New(b.feature + " window is unavailable")
	}
	restoreWindowIfNeeded(hwnd)
	showWindow.Call(hwnd, swShow)
	setForegroundWindow.Call(hwnd)
	return nil
}

func (b *batchWindow) Hide() {
	b.mu.RLock()
	hwnd := b.hwnd
	b.mu.RUnlock()
	if hwnd != 0 {
		showWindow.Call(hwnd, swHide)
	}
}

func (b *batchWindow) Close() {
	b.mu.RLock()
	w, done := b.w, b.done
	b.mu.RUnlock()
	if w != nil {
		w.Dispatch(func() { w.Terminate() })
	}
	if done != nil {
		<-done
	}
}
