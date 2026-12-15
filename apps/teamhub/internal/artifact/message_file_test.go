package artifact

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"testing"
)

func TestMessageFileCapacityIsSeparateFromPut(t *testing.T) {
	s, err := NewLocalStore(t.TempDir(), 4)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("a streamed file")
	if _, err := s.Put(t.Context(), bytes.NewReader(data)); !errors.Is(err, ErrTooLarge) {
		t.Fatal(err)
	}
	obj, err := PutMessageFile(t.Context(), s, bytes.NewReader(data))
	if err != nil || obj.Size != int64(len(data)) || obj.SHA256 != sha256.Sum256(data) || s.MaxBytes() != 4 {
		t.Fatalf("unexpected upload %v %v", obj, err)
	}
	if err := s.Delete(t.Context(), obj.Key); err != nil {
		t.Fatal(err)
	}
	available := int64(messageFileReserve + 3)
	source := &capacityReader{source: bytes.NewReader(data), available: func() (int64, error) { free := available; available = messageFileReserve; return free, nil }}
	if _, err := s.Put(t.Context(), source); !errors.Is(err, ErrStorageCapacity) {
		t.Fatalf("expected disk capacity failure, got %v", err)
	}
	if files, err := os.ReadDir(s.root); err != nil || len(files) != 0 {
		t.Fatalf("incomplete files %v, %v", files, err)
	}
}

func TestMessageFileReaderStopsBeforeReserve(t *testing.T) {
	r := &capacityReader{source: bytes.NewReader([]byte("test")), available: func() (int64, error) { return messageFileReserve, nil }}
	if n, err := io.Copy(io.Discard, r); n != 0 || !errors.Is(err, ErrStorageCapacity) {
		t.Fatalf("unexpected transfer %d %v", n, err)
	}
}
