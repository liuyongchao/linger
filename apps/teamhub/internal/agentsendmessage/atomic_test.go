package agentsendmessage

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/simplexai-labs/linger/apps/teamhub/internal/messagecreation"
)

func TestAtomicIntentHashIgnoresStagingIdentityButPreservesOrderedBusinessInput(t *testing.T) {
	input := Input{InvocationID: "agent-invocation-sha256:" + strings.Repeat("a", 64), InboxID: "room:room_example", Atomic: &AtomicInput{Segments: []PreparedSegment{{Type: "document", UploadID: "upload_0"}}, Uploads: []PreparedUpload{{UploadID: "upload_0", Filename: "report.pdf", RepresentationFormat: "pdf", MediaType: "application/pdf", SizeBytes: 3, SHA256: strings.Repeat("b", 64), ObjectKey: "object_first"}}}}
	first, err := normalizeAtomicInput(input)
	if err != nil {
		t.Fatal(err)
	}
	input.Atomic.Uploads[0].ObjectKey = "object_retry"
	second, err := normalizeAtomicInput(input)
	if err != nil {
		t.Fatal(err)
	}
	if first.canonicalRequestHash != second.canonicalRequestHash {
		t.Fatal("transport staging identity changed business receipt")
	}
	input.Atomic.Uploads[0].SHA256 = strings.Repeat("c", 64)
	changed, err := normalizeAtomicInput(input)
	if err != nil {
		t.Fatal(err)
	}
	if first.canonicalRequestHash == changed.canonicalRequestHash {
		t.Fatal("different bytes reused business receipt")
	}
}
func TestAtomicIntentRejectsMixedBranchesAndUnusedUploads(t *testing.T) {
	base := Input{InvocationID: "agent-invocation-sha256:" + strings.Repeat("a", 64), InboxID: "room:room_example"}
	for _, intent := range []*AtomicInput{
		{Segments: []PreparedSegment{{Type: "text", Content: "ok", DocumentID: "document_smuggled"}}},
		{Segments: []PreparedSegment{{Type: "fragment", Content: "<p>ok</p>", UploadID: "upload_0"}}},
		{Segments: []PreparedSegment{{Type: "text", Content: "ok"}}, Uploads: []PreparedUpload{{UploadID: "upload_0", Filename: "x", RepresentationFormat: "bin", MediaType: "application/octet-stream", SHA256: strings.Repeat("b", 64)}}},
		{Segments: []PreparedSegment{{Type: "document", UploadID: "missing"}}},
	} {
		base.Atomic = intent
		if _, err := normalizeAtomicInput(base); err == nil {
			t.Fatalf("accepted %#v", intent)
		}
	}
}

func TestAtomicExistingDocumentAcceptsCanvasPresentation(t *testing.T) {
	base := Input{InvocationID: "agent-invocation-sha256:" + strings.Repeat("a", 64), InboxID: "room:room_example"}
	base.Atomic = &AtomicInput{Segments: []PreparedSegment{{Type: "document", Content: "Email to Lisa", DocumentID: "document_canvas", Presentation: "canvas"}}}
	if _, err := normalizeAtomicInput(base); err != nil {
		t.Fatalf("canvas rejected: %v", err)
	}
	base.Atomic.Segments[0].Presentation = "banner"
	if _, err := normalizeAtomicInput(base); err == nil {
		t.Fatal("unknown presentation accepted")
	}
}

func TestAtomicSegmentDoesNotDropForbiddenEmptyProperties(t *testing.T) {
	var intent AtomicInput
	if err := json.Unmarshal([]byte(`{"segments":[{"type":"text","content":"ok","document_id":""}],"uploads":[]}`), &intent); err != nil {
		t.Fatal(err)
	}
	if err := ValidateAtomicInput(Input{InvocationID: "agent-invocation-sha256:" + strings.Repeat("a", 64), InboxID: "room:room_example", Atomic: &intent}); err == nil {
		t.Fatal("empty forbidden field disappeared before strict branch validation")
	}
}
func TestAtomicIntentRejectsImageAndVideoBranches(t *testing.T) {
	// Images and videos are ordinary documents; there is no media branch.
	for _, kind := range []string{"image", "video"} {
		intent := AtomicInput{Segments: []PreparedSegment{{Type: kind, DocumentID: "document_example"}}}
		if err := ValidateAtomicInput(Input{InvocationID: "agent-invocation-sha256:" + strings.Repeat("a", 64), InboxID: "room:room_example", Atomic: &intent}); err == nil {
			t.Fatalf("%s branch accepted", kind)
		}
	}
}

func TestContinuesDeclarationIsPartOfRequestIdentity(t *testing.T) {
	text := Input{InvocationID: "agent-invocation-sha256:" + strings.Repeat("a", 64), InboxID: "room:room_example", Atomic: &AtomicInput{Segments: []PreparedSegment{{Type: "text", Content: "On it"}}}}
	upload := Input{InvocationID: text.InvocationID, InboxID: text.InboxID, Atomic: &AtomicInput{Segments: []PreparedSegment{{Type: "document", UploadID: "upload_0"}}, Uploads: []PreparedUpload{{UploadID: "upload_0", Filename: "report.pdf", RepresentationFormat: "pdf", MediaType: "application/pdf", SizeBytes: 3, SHA256: strings.Repeat("b", 64)}}}}
	for name, input := range map[string]Input{"text": text, "upload": upload} {
		final, err := normalizeAtomicInput(input)
		if err != nil {
			t.Fatal(err)
		}
		input.Continues = true
		continuing, err := normalizeAtomicInput(input)
		if err != nil {
			t.Fatal(err)
		}
		replay, err := normalizeAtomicInput(input)
		if err != nil {
			t.Fatal(err)
		}
		if final.canonicalRequestHash == continuing.canonicalRequestHash {
			t.Fatalf("%s: same invocation with a different continuation declaration reused the receipt", name)
		}
		if continuing.canonicalRequestHash != replay.canonicalRequestHash {
			t.Fatalf("%s: identical continuing replay changed request identity", name)
		}
	}
}

func TestAtomicFragmentNeedsOneShortTitleLine(t *testing.T) {
	base := Input{InvocationID: "agent-invocation-sha256:" + strings.Repeat("a", 64), InboxID: "room:room_example"}
	fragment := func(title string) *AtomicInput {
		return &AtomicInput{Segments: []PreparedSegment{{Type: "fragment", Content: "<p>ok</p>", Title: title}}}
	}
	base.Atomic = fragment("Launch tracker")
	normalized, err := normalizeAtomicInput(base)
	if err != nil {
		t.Fatalf("titled fragment rejected: %v", err)
	}
	if got := normalized.content.Segments[0].Content; got != "Launch tracker" {
		t.Fatalf("fragment previews as %q, want its title", got)
	}
	for _, title := range []string{"", " padded", "two\nlines", strings.Repeat("あ", 121)} {
		base.Atomic = fragment(title)
		if _, err := normalizeAtomicInput(base); err == nil {
			t.Fatalf("accepted fragment title %q", title)
		}
	}
}

func TestFingerprintAtomicInputDistinguishesResourcesAndNormalizesText(t *testing.T) {
	hashA := strings.Repeat("a", 64)
	hashB := strings.Repeat("b", 64)
	plainA := Input{
		InvocationID: "agent-invocation-sha256:" + hashA,
		InboxID:      "room:room_example",
		Atomic:       &AtomicInput{Segments: []PreparedSegment{{Type: "text", Content: "Got it, working on it now."}}},
	}
	plainB := Input{
		InvocationID: "agent-invocation-sha256:" + hashB,
		InboxID:      "room:room_example",
		Continues:    true,
		Atomic:       &AtomicInput{Segments: []PreparedSegment{{Type: "text", Content: "  **Got it** — working on it now!  "}}},
	}
	if !messagecreation.MatchesDuplicate(fingerprintAtomicInput(plainB), fingerprintAtomicInput(plainA)) {
		t.Fatal("normalized text duplicate did not match")
	}

	withFileA := Input{
		InvocationID: "agent-invocation-sha256:" + hashA,
		InboxID:      "room:room_example",
		Atomic: &AtomicInput{
			Segments: []PreparedSegment{
				{Type: "text", Content: "Here is the build."},
				{Type: "document", UploadID: "upload_0", Mode: "file"},
			},
			Uploads: []PreparedUpload{{
				UploadID: "upload_0", Filename: "app.html", RepresentationFormat: "html",
				MediaType: "text/html", SizeBytes: 10, SHA256: hashA,
			}},
		},
	}
	withFileB := Input{
		InvocationID: "agent-invocation-sha256:" + hashB,
		InboxID:      "room:room_example",
		Atomic: &AtomicInput{
			Segments: []PreparedSegment{
				{Type: "text", Content: "Here is the build."},
				{Type: "document", UploadID: "upload_0", Mode: "file"},
			},
			Uploads: []PreparedUpload{{
				UploadID: "upload_0", Filename: "app.html", RepresentationFormat: "html",
				MediaType: "text/html", SizeBytes: 10, SHA256: hashB,
			}},
		},
	}
	if messagecreation.MatchesDuplicate(fingerprintAtomicInput(withFileB), fingerprintAtomicInput(withFileA)) {
		t.Fatal("different upload SHA256 falsely matched")
	}
	if !messagecreation.MatchesDuplicate(fingerprintAtomicInput(withFileA), fingerprintAtomicInput(withFileA)) {
		t.Fatal("identical upload fingerprint failed to match itself")
	}
}

func TestMessageFileSizesAndProcessingBudgets(t *testing.T) {
	file := PreparedUpload{UploadID: "upload_0", Filename: "example.bin", RepresentationFormat: "binary", MediaType: "application/octet-stream", SizeBytes: 833694985, SHA256: strings.Repeat("b", 64)}
	segment := PreparedSegment{Type: "document", UploadID: file.UploadID}
	in := Input{InvocationID: "agent-invocation-sha256:" + strings.Repeat("a", 64), InboxID: "room:room_example", Atomic: &AtomicInput{Segments: []PreparedSegment{segment}, Uploads: []PreparedUpload{file}}}
	check := func(ok bool) {
		t.Helper()
		if err := ValidateAtomicInput(in); (err == nil) != ok {
			t.Fatalf("expected accepted=%v, got %v", ok, err)
		}
	}
	check(false)
	in.LargeMessageFiles = true
	for _, size := range []int64{50 << 20, 50<<20 + 1, 833694985, 1<<30 - 1, 1 << 30} {
		in.Atomic.Uploads[0].SizeBytes = size
		check(true)
	}
	for _, size := range []int64{1<<30 + 1, 5 << 30, 1 << 53} {
		in.Atomic.Uploads[0].SizeBytes = size
		check(false)
	}
	in.Atomic.Uploads[0] = file
	in.Atomic.Segments[0] = PreparedSegment{Type: "fragment", Title: "preview", UploadID: file.UploadID}
	check(false)
	in.Atomic.Segments[0] = PreparedSegment{Type: "document", Mode: "tree", RootName: "folder", Entries: []PreparedTreeEntry{{RelativePath: "example.bin", Kind: "file", UploadID: file.UploadID}}}
	check(false)
	in.Atomic.Segments[0] = segment
	in.Atomic.Uploads[0].RepresentationFormat = "markdown"
	check(true)
	if nativeMarkdown(segment, in.Atomic.Uploads[0]) {
		t.Fatal("large Markdown must stay a file")
	}
	in.Atomic.Segments[0].Mode = "document"
	check(false)
	in.Atomic.Uploads[0].SizeBytes = 1024
	check(true)
	in.Atomic.Uploads[0].SizeBytes = 833694985
	in.Atomic.Segments[0].Mode = "file"
	check(true)
}

func TestMessageFilesCanExceedLegacyAggregate(t *testing.T) {
	in := Input{InvocationID: "agent-invocation-sha256:" + strings.Repeat("a", 64), InboxID: "room:room_example", Atomic: &AtomicInput{}}
	for i := range 11 {
		id := fmt.Sprintf("upload_%d", i)
		in.Atomic.Segments = append(in.Atomic.Segments, PreparedSegment{Type: "document", UploadID: id})
		in.Atomic.Uploads = append(in.Atomic.Uploads, PreparedUpload{UploadID: id, Filename: "f.txt", RepresentationFormat: "text", MediaType: "text/plain", SizeBytes: 50 << 20, SHA256: strings.Repeat("c", 64)})
	}
	if ValidateAtomicInput(in) == nil {
		t.Fatal("disabled switch must preserve total limit")
	}
	in.LargeMessageFiles = true
	// The limit is per file, not the combined size of ordinary attachments.
	in.Atomic.Uploads[0].SizeBytes = 1 << 30
	if err := ValidateAtomicInput(in); err != nil {
		t.Fatal(err)
	}
}
