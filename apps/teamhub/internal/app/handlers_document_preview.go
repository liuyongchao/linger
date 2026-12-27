package app

import (
	"errors"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/config"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/document"
	httpapi "github.com/simplexai-labs/linger/contracts-go/teamhubpublic"
)

func previewLinkTTL(cfg config.Config) time.Duration {
	if cfg.IsLocalInstallation() {
		return document.LocalPreviewLinkTTL
	}
	return document.PreviewLinkTTL
}

const documentPreviewCSP = "sandbox allow-scripts; default-src 'none'; script-src 'self' 'unsafe-inline' https: data: blob:; style-src 'self' 'unsafe-inline' https:; img-src 'self' data: blob: https:; font-src 'self' data: https:; media-src 'self' blob: https:; connect-src 'self'; worker-src 'self' blob:; object-src 'none'; base-uri 'none'; form-action 'none'; frame-src 'none'"

const documentPreviewPermissionsPolicy = "camera=(), microphone=(), geolocation=(), display-capture=(), payment=(), usb=()"

func (a *App) createDocumentPreviewSession(c *gin.Context) {
	principal := currentPrincipal(c)
	link, err := a.documentPreviews.Create(
		c.Request.Context(), principal.Session.AccountID, principal.Session.ID, c.Param("documentVersionId"),
	)
	switch {
	case errors.Is(err, document.ErrPreviewNotFound):
		a.writeError(c, http.StatusNotFound, "NOT_FOUND", "Document Version was not found")
		return
	case errors.Is(err, document.ErrInvalidPath):
		a.writeError(c, http.StatusConflict, "DOCUMENT_PREVIEW_INVALID_PATH", "Document preview file name is an unsupported path")
		return
	case err != nil:
		a.internalError(c, "create Document preview link", err)
		return
	}
	c.JSON(http.StatusCreated, httpapi.DocumentPreviewSession{
		PreviewUrl: link.PreviewURL, ExpiresAt: link.ExpiresAt,
	})
}

func (a *App) serveDocumentPreview(c *gin.Context) {
	// The main HTTP listener always serves previews inside an opaque sandbox.
	// Reverse proxies (including apps/web/static-host.mjs) forward /v0 and
	// rewrite Host to the upstream TeamHub host, so relaxing headers on the
	// main listener would risk serving unsandboxed HTML on the authenticated
	// Web origin. Only the dedicated preview listener relaxes sandbox headers.
	a.serveDocumentPreviewWithIsolation(c, false)
}

func (a *App) headDocumentPreview(c *gin.Context) {
	a.headDocumentPreviewWithIsolation(c, false)
}

func (a *App) serveIsolatedDocumentPreview(c *gin.Context) {
	a.serveDocumentPreviewWithIsolation(c, a.dedicatedListenerServesIsolatedPreview(c.Request))
}

func (a *App) headIsolatedDocumentPreview(c *gin.Context) {
	a.headDocumentPreviewWithIsolation(c, a.dedicatedListenerServesIsolatedPreview(c.Request))
}

func (a *App) serveDocumentPreviewWithIsolation(c *gin.Context, isolated bool) {
	file, err := a.documentPreviews.Resolve(c.Request.Context(), c.Param("token"), c.Param("previewPath"))
	if err != nil {
		c.Status(http.StatusNotFound)
		return
	}
	headerWriter := writeDocumentPreviewHeaders
	if isolated {
		headerWriter = writeIsolatedDocumentPreviewHeaders
	}
	a.writeImmutableObjectContentWithHeaders(c, immutableObjectContent{
		filename: file.Filename, mediaType: file.MediaType, objectKey: file.ObjectKey,
		sha256: file.SHA256, sizeBytes: file.SizeBytes,
	}, headerWriter)
}

func (a *App) headDocumentPreviewWithIsolation(c *gin.Context, isolated bool) {
	file, err := a.documentPreviews.Resolve(c.Request.Context(), c.Param("token"), c.Param("previewPath"))
	if err != nil {
		c.Status(http.StatusNotFound)
		return
	}
	writeDocumentPreviewHeadersForMode(c, immutableObjectContent{
		filename: file.Filename, mediaType: file.MediaType, objectKey: file.ObjectKey,
		sha256: file.SHA256, sizeBytes: file.SizeBytes,
	}, isolated)
	c.Status(http.StatusOK)
}

// dedicatedListenerServesIsolatedPreview returns true only when an isolated
// preview origin is configured AND the incoming request Host matches that
// configured preview authority. Requests reaching the dedicated socket through
// another hostname alias (for example `localhost:<preview-port>` when the
// configured preview origin is `http://127.0.0.1:<preview-port>`) fail closed
// and retain the opaque sandbox headers.
func (a *App) dedicatedListenerServesIsolatedPreview(r *http.Request) bool {
	if !a.cfg.DocumentPreviewOriginIsIsolated() {
		return false
	}
	return requestHostMatchesOrigin(r, a.cfg.DocumentPreviewPublicOrigin)
}

func requestHostMatchesOrigin(r *http.Request, origin string) bool {
	if r == nil || strings.TrimSpace(r.Host) == "" {
		return false
	}
	parsedOrigin, err := url.Parse(origin)
	if err != nil || parsedOrigin.Host == "" {
		return false
	}
	reqHost, reqPort, hasPort := splitRequestHostPort(r.Host)
	originHost := config.NormalizeHostname(parsedOrigin.Hostname())
	reqHost = config.NormalizeHostname(reqHost)
	if reqHost == "" || originHost == "" || reqHost != originHost {
		return false
	}
	defaultPort := "80"
	if strings.EqualFold(parsedOrigin.Scheme, "https") {
		defaultPort = "443"
	}
	effectiveOriginPort := parsedOrigin.Port()
	if effectiveOriginPort == "" {
		effectiveOriginPort = defaultPort
	}
	effectiveReqPort := defaultPort
	if hasPort {
		effectiveReqPort = reqPort
	}
	return effectiveReqPort == effectiveOriginPort
}

func splitRequestHostPort(rawHost string) (host, port string, hasPort bool) {
	trimmed := strings.TrimSpace(rawHost)
	if trimmed == "" {
		return "", "", false
	}
	if h, p, err := net.SplitHostPort(trimmed); err == nil {
		return strings.Trim(h, "[]"), p, true
	}
	if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
		return trimmed[1 : len(trimmed)-1], "", false
	}
	if strings.Contains(trimmed, ":") {
		// Unbracketed colon that failed SplitHostPort is malformed.
		return "", "", false
	}
	return trimmed, "", false
}

func writeDocumentPreviewHeaders(c *gin.Context, content immutableObjectContent) {
	writeDocumentPreviewHeadersForMode(c, content, false)
}

func writeIsolatedDocumentPreviewHeaders(c *gin.Context, content immutableObjectContent) {
	writeDocumentPreviewHeadersForMode(c, content, true)
}

func writeDocumentPreviewHeadersForMode(c *gin.Context, content immutableObjectContent, isolated bool) {
	disposition := mime.FormatMediaType("inline", map[string]string{"filename": content.filename})
	if disposition == "" {
		disposition = "inline"
	}
	sendAsStored(c)
	c.Header("Accept-Ranges", "bytes")
	c.Header("ETag", `"`+content.sha256+`"`)
	previewMediaType := content.mediaType
	if mediaType, params, err := mime.ParseMediaType(previewMediaType); err == nil {
		// Match the Web preview policy for generic HTML uploads without changing downloads.
		extension := strings.ToLower(path.Ext(content.filename))
		if mediaType == "application/octet-stream" && (extension == ".html" || extension == ".htm") {
			mediaType = "text/html"
		}
		if mediaType == "text/html" {
			// HTML fragments may have neither a BOM nor an encoding declaration.
			if params["charset"] == "" {
				params["charset"] = "utf-8"
			}
			previewMediaType = mime.FormatMediaType(mediaType, params)
		}
	}
	c.Header("Content-Type", previewMediaType)
	c.Header("Content-Disposition", disposition)
	c.Header("Content-Length", strconv.FormatInt(content.sizeBytes, 10))
	c.Header("Cache-Control", "private, no-store")
	// Keep Access-Control-Allow-Origin: null (without credentials) so sandboxed
	// iframe previews can load ES module siblings, and keep cross-origin CORP so
	// Markdown previews on the main Web origin can embed sibling images.
	c.Header("Access-Control-Allow-Origin", "null")
	c.Header("Cross-Origin-Resource-Policy", "cross-origin")
	c.Header("Referrer-Policy", "no-referrer")
	c.Header("X-Content-Type-Options", "nosniff")
	if !isolated {
		c.Header("Content-Security-Policy", documentPreviewCSP)
		c.Header("Permissions-Policy", documentPreviewPermissionsPolicy)
	}
}
