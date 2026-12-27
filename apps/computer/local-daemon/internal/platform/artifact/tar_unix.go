//go:build !windows

package artifact

import (
	"os"
	"syscall"
)

// OpenNewStagedFile creates an exclusive file in the private staging tree.
func OpenNewStagedFile(path string, mode os.FileMode) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, mode)
	if err != nil {
		return nil, err
	}
	// Enforce exact mode regardless of process umask.
	if err := file.Chmod(mode); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}
