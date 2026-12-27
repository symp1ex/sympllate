//go:build !windows

package wordbatch

import (
	"os"
	"os/exec"
)

func configureConverter(*exec.Cmd) {}

func commitFile(temporary, destination string) error {
	return os.Link(temporary, destination)
}
