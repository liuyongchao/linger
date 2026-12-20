package artifact

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
)

// MaxMessageFileBytes caps a large original sent by an Agent.
const MaxMessageFileBytes int64 = 1 << 30

// ErrStorageCapacity reports that the transfer cannot preserve free space.
var ErrStorageCapacity = errors.New("insufficient storage for message files")

// MessageUploads counts outstanding writes to the server's artifact volume.
type MessageUploads struct {
	pending atomic.Int64
}

// Put stages one part of a large commit. remaining includes all
// validated parts still to write, including this one.
func (m *MessageUploads) Put(ctx context.Context, store ObjectStore, source io.Reader, remaining int64) (Object, error) {
	if remaining < 0 || remaining > MaxMessageFileBytes {
		return Object{}, ErrTooLarge
	}
	guard := &capacityReader{source: io.LimitReader(source, remaining+1), available: store.AvailableBytes, pending: &m.pending, reserved: remaining}
	m.pending.Add(remaining)
	defer func() { m.pending.Add(-guard.reserved) }()
	if err := guard.check(); err != nil {
		return Object{}, err
	}
	if local, ok := store.(*LocalStore); ok {
		scoped := *local
		scoped.maxBytes = MaxMessageFileBytes
		store = &scoped
	}
	return store.Put(ctx, guard)
}

type capacityReader struct {
	source    io.Reader
	available func() (int64, error)
	pending   *atomic.Int64
	reserved  int64
	written   int64
}

func (r *capacityReader) check() error {
	const reserve = 1 << 30
	release := min(r.written, r.reserved)
	r.pending.Add(-release)
	r.reserved -= release
	r.written = 0
	available, err := r.available()
	if err != nil {
		return err
	}
	if available < reserve+r.pending.Load() {
		return ErrStorageCapacity
	}
	return nil
}

func (r *capacityReader) Read(p []byte) (int, error) {
	if r.written >= 16<<20 {
		if err := r.check(); err != nil {
			return 0, err
		}
	}
	n, err := r.source.Read(p)
	r.written += int64(n)
	return n, err
}
