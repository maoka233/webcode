//go:build !darwin && !linux

package computer

import (
	"os"
	"os/exec"
)

func inheritGate(*exec.Cmd, *os.File) {}
func configureCancellation(*exec.Cmd) {}
