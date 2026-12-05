//go:build !darwin && !linux

package computer

import "os"

func takeGate(string) (*os.File, error) {
	return nil, fault("computer_unsupported", "desktop locking is implemented for macOS and Linux test hosts only")
}
