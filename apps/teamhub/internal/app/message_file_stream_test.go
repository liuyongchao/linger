package app

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/gin-gonic/gin"
	artifactstore "github.com/simplexai-labs/linger/apps/teamhub/internal/artifact"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/collaboration"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/config"
)

func TestStreamMessageAttachment(t *testing.T) {
	for _, tc := range []struct{ name, tail string }{
		{"content first", ""}, {"unknown field", "unexpected"}, {"duplicate", "filename"}, {"duplicate file", "content"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			store, err := artifactstore.NewLocalStore(root, 4)
			if err != nil {
				t.Fatal(err)
			}
			app := &App{cfg: config.ForTest(func(cfg *config.Config) { cfg.LargeMessageFiles = true; cfg.ArtifactMaxBytes = 4 }), artifacts: store}
			var b bytes.Buffer
			w := multipart.NewWriter(&b)
			part, err := w.CreateFormFile("content", "blob")
			if err != nil {
				t.Fatal(err)
			}
			const value = "large streamed upload"
			if _, err = io.WriteString(part, value); err != nil {
				t.Fatal(err)
			}
			if err = w.WriteField("filename", "original.bin"); err != nil {
				t.Fatal(err)
			}
			if tc.tail != "" {
				if err = w.WriteField(tc.tail, "malformed"); err != nil {
					t.Fatal(err)
				}
			}
			if err = w.Close(); err != nil {
				t.Fatal(err)
			}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, "/upload", &b)
			c.Request.Header.Set("Content-Type", w.FormDataContentType())
			upload, obj, err := app.streamMessageAttachment(c)
			if tc.tail != "" {
				if !errors.Is(err, collaboration.ErrInvalidMessageAttachment) {
					t.Fatalf("malformed tail: %v", err)
				}
				if files, err := os.ReadDir(root); err != nil || len(files) != 0 {
					t.Fatalf("staged files %v, err=%v", files, err)
				}
				return
			}
			if err != nil || upload.Filename != "original.bin" || upload.MediaType != "application/octet-stream" || obj.SHA256 != sha256.Sum256([]byte(value)) || obj.Size != int64(len(value)) {
				t.Fatalf("unexpected message file: %v %v %v", upload, obj, err)
			}
			if current, err := store.Head(t.Context(), obj.Key); err != nil || current != obj {
				t.Fatalf("bad saved object: %v %v", current, err)
			}
		})
	}
}
