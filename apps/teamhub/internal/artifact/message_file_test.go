package artifact

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
)

func TestMessageFileDoesNotRaiseOtherWriteLimits(t *testing.T) {
	var uploads MessageUploads
	store, err := NewLocalStore(t.TempDir(), 4)
	if err != nil {
		t.Fatal(err)
	}
	const content = "original"
	object, err := uploads.Put(t.Context(), store, strings.NewReader(content), int64(len(content)))
	if err != nil {
		t.Fatal(err)
	}
	got, err := store.Head(t.Context(), object.Key)
	if err != nil || got != object || got.SHA256 != sha256.Sum256([]byte(content)) {
		t.Fatalf("stored original: %+v, %v", got, err)
	}
	if _, err := store.Put(t.Context(), strings.NewReader(content)); !errors.Is(err, ErrTooLarge) || store.MaxBytes() != 4 {
		t.Fatalf("ordinary Put limit changed: %d, %v", store.MaxBytes(), err)
	}
}

type messageDisk struct {
	*LocalStore
	free int64
}

func (d *messageDisk) AvailableBytes() (int64, error) {
	free := d.free
	d.free = 0
	return free, nil
}

func TestMessageFileRemovesStagingOnLostCapacityAndCancellation(t *testing.T) {
	var uploads MessageUploads
	root := t.TempDir()
	store, err := NewLocalStore(root, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	const size = (16 << 20) + 1
	disk := &messageDisk{LocalStore: store, free: 1<<30 + size}
	source := strings.NewReader(strings.Repeat("a", size))
	if _, err := uploads.Put(t.Context(), disk, source, size); !errors.Is(err, ErrStorageCapacity) || source.Len() == 0 || source.Len() == size {
		t.Fatalf("expected a mid-transfer stop, remaining=%d err=%v", source.Len(), err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	disk.free = 1<<30 + 3
	if _, err := uploads.Put(ctx, disk, &cancelOnRead{contents: []byte("abc"), cancel: cancel}, 3); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		t.Fatalf("staged files left: %v %v", entries, err)
	}
}

type limitedVolume struct {
	ObjectStore
}

func (limitedVolume) AvailableBytes() (int64, error) { return (1 << 30) + 4, nil }

func TestMessageUploadsProtectReserveAndReleaseOnAbort(t *testing.T) {
	var uploads MessageUploads
	root := t.TempDir()
	store, err := NewLocalStore(root, 32)
	if err != nil {
		t.Fatal(err)
	}
	volume := limitedVolume{store}

	reader, writer := io.Pipe()
	done := make(chan error, 1)
	go func() {
		_, err := uploads.Put(t.Context(), volume, reader, 4)
		_ = reader.CloseWithError(err)
		done <- err
	}()
	if _, err := writer.Write([]byte("a")); err != nil {
		t.Fatal(err)
	}
	_, second := uploads.Put(t.Context(), volume, bytes.NewReader([]byte("x")), 1)
	_ = writer.CloseWithError(context.Canceled)
	if first := <-done; !errors.Is(first, context.Canceled) || !errors.Is(second, ErrStorageCapacity) {
		t.Fatalf("interrupted transfer = %v, overlapping transfer = %v", first, second)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatalf("staged files after abort = %v, err = %v", entries, err)
	}
	if _, err := uploads.Put(t.Context(), volume, bytes.NewReader([]byte("data")), 4); err != nil {
		t.Fatalf("reserve was not released after abort: %v", err)
	}
}
