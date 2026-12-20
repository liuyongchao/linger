package agentsendmessage

import (
	artifactstore "github.com/simplexai-labs/linger/apps/teamhub/internal/artifact"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/document"
)

const (
	maxBoundedUploadBytes = 512 << 20
	maxFragmentBytes      = 2 << 20
)

// UploadPolicy is deployment state, excluded from the message and its receipt.
// The zero value retains the ordinary per-file and aggregate limits.
type UploadPolicy struct {
	LargeFiles bool
}

// MaxTotalBytes bounds the uploaded content, excluding multipart overhead.
func (p UploadPolicy) MaxTotalBytes() int64 {
	if p.LargeFiles {
		return artifactstore.MaxMessageFileBytes
	}
	return maxBoundedUploadBytes
}

// UploadLimitError identifies the file or aggregate limit exceeded by a commit.
type UploadLimitError struct {
	Limit int64
	Total bool
}

func (e *UploadLimitError) Error() string { return "message upload exceeds size limit" }

func (s PreparedSegment) nativeMarkdown(u PreparedUpload) bool {
	return s.Type == "document" && u.RepresentationFormat == "markdown" &&
		(s.Mode == "document" || s.Mode == "" && u.SizeBytes <= document.MaxImportBytes)
}

func (p UploadPolicy) validate(uploads []PreparedUpload, requiresProcessing map[string]bool) error {
	var total, processed int64
	for _, u := range uploads {
		limit := int64(document.MaxImportBytes)
		if p.LargeFiles && !requiresProcessing[u.UploadID] {
			limit = artifactstore.MaxMessageFileBytes
		}
		if u.SizeBytes > limit {
			return &UploadLimitError{Limit: limit}
		}
		total += u.SizeBytes
		if requiresProcessing[u.UploadID] {
			processed += u.SizeBytes
		}
	}
	if processed > maxBoundedUploadBytes {
		return &UploadLimitError{Limit: maxBoundedUploadBytes, Total: true}
	}
	if total > p.MaxTotalBytes() {
		return &UploadLimitError{Limit: p.MaxTotalBytes(), Total: true}
	}
	return nil
}

// LargeUploadBytes returns how much disk space the validated request needs.
// Small commits keep the ordinary storage and timeout behavior.
func (input Input) LargeUploadBytes() int64 {
	if !input.UploadPolicy.LargeFiles || input.Atomic == nil {
		return 0
	}
	var total, largest int64
	for _, u := range input.Atomic.Uploads {
		total += u.SizeBytes
		largest = max(largest, u.SizeBytes)
	}
	if largest > document.MaxImportBytes || total > maxBoundedUploadBytes {
		return total
	}
	return 0
}
