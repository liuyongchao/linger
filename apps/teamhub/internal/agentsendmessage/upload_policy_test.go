package agentsendmessage

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/simplexai-labs/linger/apps/teamhub/internal/messagecreation"
)

func messageFiles(sizes ...int64) Input {
	input := Input{
		InvocationID: "agent-invocation-sha256:" + strings.Repeat("b", 64), InboxID: "room:example",
		UploadPolicy: UploadPolicy{LargeFiles: true}, Atomic: &AtomicInput{},
	}
	for i, size := range sizes {
		id := fmt.Sprintf("upload_%d", i)
		input.Atomic.Uploads = append(input.Atomic.Uploads, PreparedUpload{
			UploadID: id, Filename: id + ".mp4", RepresentationFormat: "mp4",
			MediaType: "video/mp4", SizeBytes: size, SHA256: strings.Repeat("a", 64),
		})
		input.Atomic.Segments = append(input.Atomic.Segments, PreparedSegment{Type: "document", UploadID: id})
	}
	return input
}

func requireUploadLimit(t *testing.T, input Input, limit int64, total bool) {
	t.Helper()
	err := ValidateAtomicInput(input)
	var failure *UploadLimitError
	if !errors.As(err, &failure) || failure.Limit != limit || failure.Total != total {
		t.Fatalf("expected limit %d, total=%v, got %#v", limit, total, err)
	}
}

func TestOriginalMessageFileLimits(t *testing.T) {
	input := messageFiles(1 << 30)
	input.Atomic.Segments = append(input.Atomic.Segments, input.Atomic.Segments[0])
	if err := ValidateAtomicInput(input); err != nil || input.LargeUploadBytes() != 1<<30 {
		t.Fatalf("one original referenced twice: %v", err)
	}
	requireUploadLimit(t, messageFiles(1<<30+1), 1<<30, false)
	requireUploadLimit(t, messageFiles(1<<30, 1), 1<<30, true)
	input.UploadPolicy = UploadPolicy{}
	requireUploadLimit(t, input, 50<<20, false)
	input = messageFiles(50 << 20)
	input.UploadPolicy = UploadPolicy{}
	first, err := normalizeAtomicInput(input)
	if err != nil {
		t.Fatal(err)
	}
	input.UploadPolicy.LargeFiles = true
	second, err := normalizeAtomicInput(input)
	if err != nil || first.canonicalRequestHash != second.canonicalRequestHash || input.LargeUploadBytes() != 0 {
		t.Fatalf("ordinary attachment changed when enabling large files: %v", err)
	}
	input.Atomic.Uploads = append(input.Atomic.Uploads, input.Atomic.Uploads[0])
	input.Atomic.Uploads[1].SizeBytes++
	if !errors.Is(ValidateAtomicInput(input), ErrInvalid) {
		t.Fatal("accepted conflicting metadata for one upload")
	}
}

func TestMessageMarkdownImportLimits(t *testing.T) {
	input := messageFiles(50 << 20)
	upload := &input.Atomic.Uploads[0]
	upload.Filename, upload.MediaType, upload.RepresentationFormat = "story.md", "text/markdown", "markdown"
	check := func(want string) {
		t.Helper()
		if err := ValidateAtomicInput(input); err != nil {
			t.Fatal(err)
		}
		if got := fingerprintAtomicInput(input).Resources[0].Kind; got != want {
			t.Fatalf("resource kind %v, want %v", got, want)
		}
	}
	check(messagecreation.ResourceKindUploadNative)
	input.Atomic.Segments[0].Mode = "file"
	check(messagecreation.ResourceKindUploadFile)
	upload.SizeBytes++
	input.Atomic.Segments[0].Mode = ""
	check(messagecreation.ResourceKindUploadFile)
	input.Atomic.Segments[0].Mode = "document"
	requireUploadLimit(t, input, 50<<20, false)
}

func TestSharedMessageUploadsRetainStrictestUse(t *testing.T) {
	input := messageFiles(50<<20 + 1)
	file := input.Atomic.Segments[0]
	tree := PreparedSegment{Type: "document", Mode: "tree", RootName: "examples", Entries: []PreparedTreeEntry{{RelativePath: "one.mp4", Kind: "file", UploadID: file.UploadID}}}
	for _, order := range [][]PreparedSegment{{file, tree}, {tree, file}} {
		input.Atomic.Segments = order
		requireUploadLimit(t, input, 50<<20, false)
	}
	input = messageFiles(2 << 20)
	input.Atomic.Segments = append(input.Atomic.Segments, PreparedSegment{Type: "fragment", Title: "Overview", UploadID: "upload_0"})
	if err := ValidateAtomicInput(input); err != nil {
		t.Fatal(err)
	}
	input.Atomic.Segments = append(input.Atomic.Segments, PreparedSegment{Type: "fragment", Title: "More", Content: "x"})
	requireUploadLimit(t, input, 2<<20, true)
}

func TestAggregateBoundedMessageUploads(t *testing.T) {
	sizes := make([]int64, 11)
	for i := range sizes {
		sizes[i] = 50 << 20
	}
	input := messageFiles(sizes...)
	input.UploadPolicy.LargeFiles = false
	requireUploadLimit(t, input, 512<<20, true)
	input.UploadPolicy.LargeFiles = true
	if err := ValidateAtomicInput(input); err != nil || input.LargeUploadBytes() != 550<<20 {
		t.Fatalf("originals over 512 MiB: %v", err)
	}
	for i := range input.Atomic.Uploads {
		input.Atomic.Uploads[i].RepresentationFormat = "markdown"
	}
	requireUploadLimit(t, input, 512<<20, true)
	input.Atomic.Uploads[10].SizeBytes = 12 << 20
	if err := ValidateAtomicInput(input); err != nil {
		t.Fatalf("exactly 512 MiB of imports: %v", err)
	}
}
