//go:build !windows

package live

import (
	"os"
	"os/exec"
)

func inheritPreview(cmd *exec.Cmd, f *os.File) (uintptr, error) {
	fd := uintptr(3 + len(cmd.ExtraFiles))
	cmd.ExtraFiles = append(cmd.ExtraFiles, f)
	return fd, nil
}
func attachWorkerProcess(_ *exec.Cmd) error { return nil }

func initMediaWorkerOS() {}
