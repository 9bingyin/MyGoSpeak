//go:build !windows

package live

import (
	"os"
	"os/exec"

	"mygospeak/internal/liveengine"
)

func inheritPreview(cmd *exec.Cmd, f *os.File) (uintptr, error) {
	fd := uintptr(3 + len(cmd.ExtraFiles))
	cmd.ExtraFiles = append(cmd.ExtraFiles, f)
	return fd, nil
}
func attachWorkerProcess(_ *exec.Cmd) error { return nil }

func initMediaWorkerOS() {}

type textureLeases struct{}

func (*textureLeases) retain(uint64, *liveengine.YUVFrameInfo) bool { return true }
func (*textureLeases) close()                                       {}

type textureReceiver struct{ id uint64 }

func (*textureReceiver) open(*os.Process, []byte) (*Frame, error) {
	return nil, os.ErrInvalid
}
