package app

import (
	"errors"
	"io"
	"math"
	"mime/multipart"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	artifactstore "github.com/simplexai-labs/linger/apps/teamhub/internal/artifact"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/collaboration"
)

// Refresh only while bytes are moving. An active transfer can outlast the
// upload deadline without granting a stalled peer an unlimited connection.
type messageUploadBody struct {
	io.ReadCloser
	ctx       *gin.Context
	refreshAt time.Time
}

func (r *messageUploadBody) Read(p []byte) (int, error) {
	if time.Now().After(r.refreshAt) {
		if err := extendUploadReadDeadline(r.ctx); err != nil {
			return 0, err
		}
		r.refreshAt = time.Now().Add(uploadReadTimeout / 2)
	}
	return r.ReadCloser.Read(p)
}

func messageMultipartReader(c *gin.Context) (*multipart.Reader, error) {
	c.Request.Body = &messageUploadBody{ReadCloser: c.Request.Body, ctx: c, refreshAt: time.Now().Add(uploadReadTimeout / 2)}
	return agentFileToolMultipartReader(c, math.MaxInt64)
}

func (a *App) putMessageFile(c *gin.Context, source io.Reader) (artifactstore.Object, error) {
	if a.cfg.LargeMessageFiles {
		return artifactstore.PutMessageFile(c.Request.Context(), a.artifacts, source)
	}
	return a.artifacts.Put(c.Request.Context(), source)
}

// Stream one content part directly to the object volume. Form fields may
// precede or follow it. A malformed tail must not leave a published object.
func (a *App) streamMessageAttachment(c *gin.Context) (upload collaboration.MessageAttachmentUpload, object artifactstore.Object, err error) {
	invalid := collaboration.ErrInvalidMessageAttachment
	reader, err := messageMultipartReader(c)
	if err != nil {
		return upload, object, invalid
	}
	defer func() {
		if err != nil && object.Key != "" {
			if deleteErr := artifactstore.DeleteDetached(c.Request.Context(), a.artifacts, object.Key); deleteErr != nil {
				a.logger.Error("remove invalid message attachment", "object_key", object.Key, "error", deleteErr)
			}
		}
	}()
	seen := make(map[string]bool)
	for {
		part, nextErr := reader.NextPart()
		if errors.Is(nextErr, io.EOF) {
			break
		}
		if nextErr != nil || seen[part.FormName()] {
			return upload, object, invalid
		}
		name := part.FormName()
		seen[name] = true
		switch name {
		case "content":
			if part.FileName() == "" {
				return upload, object, invalid
			}
			object, err = a.putMessageFile(c, part)
			if err != nil {
				return upload, object, err
			}
		case "filename", "media_type":
			if part.FileName() != "" {
				return upload, object, invalid
			}
			value, readErr := io.ReadAll(io.LimitReader(part, 256))
			if readErr != nil || len(value) > 255 {
				return upload, object, invalid
			}
			if name == "filename" {
				upload.Filename = strings.TrimSpace(string(value))
			} else {
				upload.MediaType = strings.TrimSpace(string(value))
			}
		default:
			return upload, object, invalid
		}
	}
	if upload.Filename == "" || object.Key == "" {
		return upload, object, invalid
	}
	if upload.MediaType == "" {
		upload.MediaType = "application/octet-stream"
	}
	upload.MediaType = collaboration.NormalizeMessageAttachmentMediaType(upload.Filename, upload.MediaType)
	return upload, object, nil
}
