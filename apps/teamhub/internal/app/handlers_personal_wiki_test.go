package app

import (
	"testing"
	"time"

	"github.com/simplexai-labs/linger/apps/teamhub/internal/memoryclient"
	"github.com/simplexai-labs/linger/contracts-go/nodeservicesinternal"
	httpapi "github.com/simplexai-labs/linger/contracts-go/teamhubpublic"
)

func TestPersonalMemoryEntryModelForwardsSummaryStatus(t *testing.T) {
	now := time.Date(2026, 12, 23, 2, 43, 0, 0, time.UTC)
	unavailable := nodeservicesinternal.MeetingSummaryStatusUnavailable
	canRegenerate := true

	entry := personalMemoryEntryModel(memoryclient.MemoryEntry{
		Id:        "meeting_1",
		Kind:      nodeservicesinternal.MemoryEntryKindMeeting,
		Path:      "Meetings/2026/12/23/Meeting 10-43-00",
		Title:     "Founder interview",
		UpdatedAt: now,
		Meeting: &nodeservicesinternal.MeetingFiles{
			CaptureId:            "capture_1",
			StartedAt:            now,
			RecordingDocumentId:  "doc_rec",
			RecordingVersionId:   "ver_rec",
			RecordingFilename:    "recording.m4a",
			TranscriptDocumentId: "doc_tr",
			TranscriptVersionId:  "ver_tr",
			SummaryReady:         false,
			SummaryStatus:        &unavailable,
			CanRegenerate:        &canRegenerate,
		},
	})

	if entry.Meeting == nil || entry.Meeting.SummaryStatus == nil {
		t.Fatalf("expected SummaryStatus to be forwarded")
	}
	if *entry.Meeting.SummaryStatus != httpapi.MeetingSummaryStatusUnavailable {
		t.Fatalf("got SummaryStatus %q, want %q", *entry.Meeting.SummaryStatus, httpapi.MeetingSummaryStatusUnavailable)
	}
	if entry.Meeting.CanRegenerate == nil || !*entry.Meeting.CanRegenerate {
		t.Fatalf("expected CanRegenerate=true to be forwarded")
	}

	legacy := personalMemoryEntryModel(memoryclient.MemoryEntry{
		Id:        "meeting_2",
		Kind:      nodeservicesinternal.MemoryEntryKindMeeting,
		Path:      "Meetings/2026/12/23/Meeting 10-43-00",
		Title:     "Legacy meeting",
		UpdatedAt: now,
		Meeting: &nodeservicesinternal.MeetingFiles{
			CaptureId:            "capture_2",
			StartedAt:            now,
			RecordingDocumentId:  "doc_rec",
			RecordingVersionId:   "ver_rec",
			RecordingFilename:    "recording.m4a",
			TranscriptDocumentId: "doc_tr",
			TranscriptVersionId:  "ver_tr",
			SummaryReady:         false,
		},
	})
	if legacy.Meeting == nil || legacy.Meeting.SummaryStatus != nil || legacy.Meeting.CanRegenerate != nil {
		t.Fatalf("expected nil SummaryStatus and CanRegenerate to remain nil")
	}
}
