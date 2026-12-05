//go:build darwin || linux

package computer

import (
	"os"
	"os/exec"
	"syscall"
	"time"
)

func inheritGate(cmd *exec.Cmd, gate *os.File) { cmd.ExtraFiles = []*os.File{gate} }
func configureCancellation(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return cmd.Process.Signal(syscall.SIGTERM)
	}
	cmd.WaitDelay = time.Second
}
