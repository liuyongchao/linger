package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/agentauth"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/agentsendmessage"
	teamhubagentapi "github.com/simplexai-labs/linger/contracts-go/teamhubagentapi"
)

func sendCommitParts(t *testing.T, a *App, sizes []int64, data ...string) (*httptest.ResponseRecorder, int) {
	t.Helper()
	var intent agentsendmessage.AtomicInput
	for i, size := range sizes {
		id := fmt.Sprintf("upload_%d", i)
		intent.Segments = append(intent.Segments, agentsendmessage.PreparedSegment{Type: "document", UploadID: id})
		intent.Uploads = append(intent.Uploads, agentsendmessage.PreparedUpload{UploadID: id, Filename: "original.mp4", RepresentationFormat: "mp4", MediaType: "video/mp4", SizeBytes: size, SHA256: strings.Repeat("a", 64)})
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	metadata, err := form.CreateFormField("metadata")
	if err != nil {
		t.Fatal(err)
	}
	if err = json.NewEncoder(metadata).Encode(gin.H{"invocation_id": "agent-invocation-sha256:" + strings.Repeat("b", 64), "inbox_id": "room:room_example", "segments": intent.Segments, "uploads": intent.Uploads}); err != nil {
		t.Fatal(err)
	}
	for i, part := range data {
		file, err := form.CreateFormFile("file", intent.Uploads[i].UploadID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = fmt.Fprint(file, part); err != nil {
			t.Fatal(err)
		}
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(response)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/agent/v1/messages/commit", &body)
	c.Request.Header.Set("Content-Type", form.FormDataContentType())
	c.Request.Header.Set("Authorization", "Bearer fixture")
	a.commitAgentMessage(c)
	return response, body.Len()
}

type uploadDeadlineRecorder struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
}

func (w *uploadDeadlineRecorder) SetReadDeadline(deadline time.Time) error {
	w.deadlines = append(w.deadlines, deadline)
	return nil
}

func TestMessageFileRenewsDeadlineOnlyOnProgress(t *testing.T) {
	w := &uploadDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	c, _ := gin.CreateTestContext(w)
	r := &progressReader{Reader: strings.NewReader("abc"), c: c}
	buf := make([]byte, 1)
	start := time.Now()
	if _, err := io.ReadFull(r, buf); err != nil || len(w.deadlines) != 1 || w.deadlines[0].Before(start.Add(uploadReadTimeout)) {
		t.Fatalf("first progress: deadlines=%v err=%v", w.deadlines, err)
	}
	if _, err := io.ReadFull(r, buf); err != nil || len(w.deadlines) != 1 {
		t.Fatalf("renewal on every byte: deadlines=%v err=%v", w.deadlines, err)
	}
	r.next = time.Time{}
	if _, err := io.ReadFull(r, buf); err != nil || len(w.deadlines) != 2 {
		t.Fatalf("no renewal on later progress: deadlines=%v err=%v", w.deadlines, err)
	}
	r.next = time.Time{}
	if _, err := r.Read(buf); !errors.Is(err, io.EOF) || len(w.deadlines) != 2 {
		t.Fatalf("renewal without data: deadlines=%v err=%v", w.deadlines, err)
	}
}

func TestCommitReportsUploadLimitBeforeReadingFiles(t *testing.T) {
	response, _ := sendCommitParts(t, &App{}, []int64{50<<20 + 1})
	var result teamhubagentapi.AgentApiErrorEnvelope
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	details := result.Error.Details
	if response.Code != http.StatusRequestEntityTooLarge || result.Error.Code != teamhubagentapi.AgentApiErrorCodePayloadTooLarge || details == nil || details.MaxFileBytes == nil || *details.MaxFileBytes != 50<<20 || details.MaxTotalBytes != nil {
		t.Fatalf("got %d %s, want the default file limit", response.Code, response.Body.String())
	}
	a := &App{}
	a.cfg.LargeMessageFiles = true
	response, _ = sendCommitParts(t, a, []int64{1 << 30, 1})
	var combined teamhubagentapi.AgentApiErrorEnvelope
	if err := json.Unmarshal(response.Body.Bytes(), &combined); err != nil {
		t.Fatal(err)
	}
	details = combined.Error.Details
	if response.Code != http.StatusRequestEntityTooLarge || combined.Error.Code != teamhubagentapi.AgentApiErrorCodePayloadTooLarge || details == nil || details.MaxTotalBytes == nil || *details.MaxTotalBytes != 1<<30 || details.MaxFileBytes != nil {
		t.Fatalf("got %d %s, want the combined limit", response.Code, response.Body.String())
	}
}

func TestCommitLargeUploadChecksTargetAndStorage(t *testing.T) {
	a := &App{agentSendMessages: agentsendmessage.New(nil, nil, nil, nil)}
	a.cfg.LargeMessageFiles = true
	a.agentAuth = stubScreenshotAuth{auth: agentauth.Authorization{RoomID: "other"}}
	if response, _ := sendCommitParts(t, a, []int64{1 << 30}); response.Code != http.StatusForbidden {
		t.Fatalf("unauthorized target reached file handling: %d %s", response.Code, response.Body.String())
	}
	a.agentAuth = stubScreenshotAuth{auth: agentauth.Authorization{RoomID: "room_example"}}
	store := &memoryObjectStore{}
	a.artifacts = store
	response, _ := sendCommitParts(t, a, []int64{1 << 30}, "short")
	if response.Code != http.StatusInsufficientStorage || len(store.objects) != 0 {
		t.Fatalf("disk reserve: %d %s", response.Code, response.Body.String())
	}
	response, _ = sendCommitParts(t, a, []int64{3}, "abc")
	if response.Code != http.StatusBadRequest || len(store.objects) != 0 || len(store.deleted) != 1 {
		t.Fatalf("digest mismatch: %d %s deleted=%v", response.Code, response.Body.String(), store.deleted)
	}
	response, unread := sendCommitParts(t, a, []int64{3}, strings.Repeat("a", 64<<10))
	if response.Code != http.StatusBadRequest || unread == 0 || len(store.objects) != 0 || len(store.deleted) != 2 {
		t.Fatalf("oversized part: %d unread=%d deleted=%v", response.Code, unread, store.deleted)
	}
}
