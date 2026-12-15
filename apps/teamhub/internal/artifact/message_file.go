package artifact

import (
	"context"
	"errors"
	"io"
)

// MaxMessageFileBytes applies to the original file, excluding multipart framing.
const MaxMessageFileBytes int64 = 1 << 30

// Keep the same free space on the volume as Document Assets. Check again
// while writing so simultaneous uploads also see changes to available space.
const messageFileReserve = 1 << 30

// ErrStorageCapacity signals that a write would consume the local disk reserve.
var ErrStorageCapacity = errors.New("insufficient storage for message attachment")

// PutMessageFile streams an original attachment through the same atomic,
// hashing writer. Ordinary Put and remote adapters retain their own budgets.
func PutMessageFile(ctx context.Context, store ObjectStore, source io.Reader) (Object, error) {
	local, ok := store.(*LocalStore)
	if !ok {
		obj, err := store.Put(ctx, io.LimitReader(source, MaxMessageFileBytes+1))
		if err == nil && obj.Size > MaxMessageFileBytes {
			return Object{}, errors.Join(ErrTooLarge, DeleteDetached(ctx, store, obj.Key))
		}
		return obj, err
	}
	dest := *local
	dest.maxBytes = MaxMessageFileBytes
	return dest.Put(ctx, &capacityReader{source: source, available: local.AvailableBytes})
}

type capacityReader struct {
	source    io.Reader
	available func() (int64, error)
	remaining int64
}

func (r *capacityReader) Read(p []byte) (int, error) {
	if r.remaining == 0 {
		free, err := r.available()
		if err != nil {
			return 0, err
		}
		if free <= messageFileReserve {
			return 0, ErrStorageCapacity
		}
		r.remaining = min(16<<20, free-messageFileReserve)
	}
	n, err := r.source.Read(p[:min(int64(len(p)), r.remaining)])
	r.remaining -= int64(n)
	return n, err
}
