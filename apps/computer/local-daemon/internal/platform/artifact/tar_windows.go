package artifact

import "os"

// OpenNewStagedFile creates an exclusive file in the private staging tree.
func OpenNewStagedFile(path string, mode os.FileMode) (*os.File, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
}
