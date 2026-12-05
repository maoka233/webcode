//go:build windows

package node

import (
	"fmt"
	"os/exec"
	"syscall"
)

func defaultShell() string              { return "cmd.exe" }
func shellArgs(command string) []string { return []string{"/D", "/S", "/C", command} }
func detach(cmd *exec.Cmd)              { cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x00000208} }

// cmd.exe parses the raw command line itself; Go's default argument escaping
// would backslash-escape the user's quotes and change the command's meaning.
func prepareCommand(cmd *exec.Cmd, shell, command string) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x08000200, CmdLine: syscall.EscapeArg(shell) + ` /D /S /C "` + command + `"`}
}

// Cancel only the recorded job tree. Native Windows acceptance is still required.
func terminateCommand(cmd *exec.Cmd, force bool) error {
	if cmd.Process == nil {
		return nil
	}
	kill := exec.Command("taskkill.exe", "/PID", fmt.Sprint(cmd.Process.Pid), "/T", "/F")
	kill.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	return kill.Run()
}

// Directory fsync is not provided by this Windows prototype; file content is synced.
func syncDirectory(path string) error { return nil }
