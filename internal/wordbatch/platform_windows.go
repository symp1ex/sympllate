//go:build windows

package wordbatch

import (
	"os/exec"
	"strings"
	"syscall"
)

func configureConverter(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
}

func commitFile(temporary, destination string) error {
	from, err := syscall.UTF16PtrFromString(extendedPath(temporary))
	if err != nil {
		return err
	}
	to, err := syscall.UTF16PtrFromString(extendedPath(destination))
	if err != nil {
		return err
	}
	// MoveFile publishes atomically on the same volume and fails if to exists.
	return syscall.MoveFile(from, to)
}

func extendedPath(path string) string {
	if len(path) < 248 || strings.HasPrefix(path, `\\?\`) {
		return path
	}
	if strings.HasPrefix(path, `\\`) {
		return `\\?\UNC\` + path[2:]
	}
	return `\\?\` + path
}
