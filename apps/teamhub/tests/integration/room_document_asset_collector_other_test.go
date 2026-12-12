//go:build !unix

package integration_test

import (
	"testing"
	"time"

	artifactstore "github.com/simplexai-labs/linger/apps/teamhub/internal/artifact"
)

// Without filesystem FIFOs, block the same read at the object store boundary.
func blockAssetCollector(t *testing.T, storage artifactstore.ObjectStore, _ string, _ []byte) (artifactstore.ObjectStore, func()) {
	t.Helper()
	blocked := &blockingHeadObjectStore{ObjectStore: storage, started: make(chan struct{}), release: make(chan struct{})}
	return blocked, func() {
		t.Helper()
		receiveWithin(t, blocked.started, 5*time.Second)
		close(blocked.release)
	}
}
