//go:build darwin || linux

package computer

import (
	"os"
	"path/filepath"
	"syscall"
)

// Only close the descriptor: a helper inherits the open file description.
// Explicit LOCK_UN would release the lock while the helper is still running.
func takeGate(directory string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(directory, "desktop.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if err == syscall.EWOULDBLOCK || err == syscall.EAGAIN {
			return nil, fault("desktop_busy", "another desktop call is in progress; it was not queued")
		}
		return nil, err
	}
	return f, nil
}
