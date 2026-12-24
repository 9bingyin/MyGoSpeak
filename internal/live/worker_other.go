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

func (captureRequest) windowCheck() func() (bool, error) { return nil }

type textureLease struct{}

func (*textureLease) retain(*shmRing, *liveengine.YUVFrameInfo) error { return nil }
func (*textureLease) release(*shmRing) error                          { return nil }

type textureReceiver struct{}

func (*textureReceiver) open(*os.Process, *shmRing, []byte) (*Frame, error) {
	return nil, os.ErrInvalid
}
