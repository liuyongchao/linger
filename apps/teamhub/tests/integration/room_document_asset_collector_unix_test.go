//go:build unix

package integration_test

import (
	"os"
	"syscall"
	"testing"

	artifactstore "github.com/simplexai-labs/linger/apps/teamhub/internal/artifact"
)

func blockAssetCollector(t *testing.T, storage artifactstore.ObjectStore, objectPath string, contents []byte) (artifactstore.ObjectStore, func()) {
	t.Helper()
	if err := os.Remove(objectPath); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(objectPath, 0o600); err != nil {
		t.Fatal(err)
	}
	return storage, func() {
		t.Helper()
		fifo, err := os.OpenFile(objectPath, os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fifo.Write(contents); err != nil {
			_ = fifo.Close()
			t.Fatal(err)
		}
		if err := fifo.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
