//go:build !windows

package node

import (
	"os"
	"os/exec"
	"syscall"
)

func defaultShell() string              { return "sh" }
func shellArgs(command string) []string { return []string{"-c", command} }
func detach(cmd *exec.Cmd)              { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }
func prepareCommand(cmd *exec.Cmd, _, _ string) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }

// Cancel only the process group belonging to this job; never signal by executable name.
func terminateCommand(cmd *exec.Cmd, force bool) error {
	if cmd.Process == nil {
		return nil
	}
	sig := syscall.SIGTERM
	if force {
		sig = syscall.SIGKILL
	}
	e := syscall.Kill(-cmd.Process.Pid, sig)
	if e == syscall.ESRCH {
		return nil
	}
	return e
}
func syncDirectory(path string) error {
	d, e := os.Open(path)
	if e != nil {
		return e
	}
	defer d.Close()
	return d.Sync()
}
