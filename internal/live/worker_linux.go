//go:build linux

package live

import (
	"os"
	"os/exec"
	"syscall"
)

func configureWorkerCmd(cmd *exec.Cmd, extraFD *os.File) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Pdeathsig: syscall.SIGKILL,
	}
	if extraFD != nil {
		cmd.ExtraFiles = []*os.File{extraFD}
	}
}
