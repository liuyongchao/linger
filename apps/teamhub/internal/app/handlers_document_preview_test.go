package app

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/config"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/document"
	"golang.org/x/net/html/charset"
)

func TestDocumentPreviewAllowsPresentationInsideOpaqueSandbox(t *testing.T) {
	response := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(response)
	writeDocumentPreviewHeaders(context, immutableObjectContent{
		filename: "page.html", mediaType: "text/html", sha256: strings.Repeat("a", 64), sizeBytes: 42,
	})
	csp := response.Header().Get("Content-Security-Policy")
	for _, directive := range []string{
		"sandbox allow-scripts", "script-src 'self' 'unsafe-inline'",
		"style-src 'self' 'unsafe-inline' https:",
		"font-src 'self' data: https:", "connect-src 'self'", "frame-src 'none'",
	} {
		if !strings.Contains(csp, directive) {
			t.Fatalf("missing %q in preview CSP: %s", directive, csp)
		}
	}
	if strings.Contains(csp, "allow-same-origin") {
		t.Fatal("HTML preview must retain an opaque origin even when opened directly")
	}
}

func TestDocumentPreviewDecodesUTF8HTMLFragment(t *testing.T) {
	// Generated fragments can put more than 1024 bytes of CSS before the first non-ASCII text.
	fragment := "<style>" + strings.Repeat(" ", 1100) + "</style><div>Café déjà vu → Größe 🧭</div>"
	response := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(response)
	writeDocumentPreviewHeaders(context, immutableObjectContent{
		filename: "visual-fragment.html", mediaType: "text/html", sha256: strings.Repeat("a", 64), sizeBytes: int64(len(fragment)),
	})
	if _, err := response.WriteString(fragment); err != nil {
		t.Fatal(err)
	}
	reader, err := charset.NewReader(response.Body, response.Header().Get("Content-Type"))
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if string(decoded) != fragment {
		t.Fatalf("HTML preview decoded as %q, want %q", decoded, fragment)
	}
}

func TestDocumentPreviewContentType(t *testing.T) {
	for _, test := range []struct{ name, mediaType, want string }{
		{"HTML defaults to UTF-8", "text/html", "text/html; charset=utf-8"},
		{"HTML parameters retained", "Text/HTML; profile=preview", "text/html; charset=utf-8; profile=preview"},
		{"explicit charset retained", "text/html; charset=gbk", "text/html; charset=gbk"},
		{"image unchanged", "image/png", "image/png"},
		{"CSS unchanged", "text/css", "text/css"},
		{"invalid media type unchanged", "text/html; broken", "text/html; broken"},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			context, _ := gin.CreateTestContext(response)
			writeDocumentPreviewHeaders(context, immutableObjectContent{filename: "file", mediaType: test.mediaType})
			if got := response.Header().Get("Content-Type"); got != test.want {
				t.Fatalf("Content-Type = %q, want %q", got, test.want)
			}
		})
	}
}

func TestDocumentPreviewGenericHTMLContentType(t *testing.T) {
	for _, test := range []struct{ filename, mediaType, want string }{
		{"index.html", "application/octet-stream", "text/html; charset=utf-8"},
		{"INDEX.HTM", "application/octet-stream", "text/html; charset=utf-8"},
		{"index.html", "application/octet-stream; charset=gbk", "text/html; charset=gbk"},
		{"index.html", "text/plain", "text/plain"},
		{"notes.txt", "application/octet-stream", "application/octet-stream"},
	} {
		t.Run(test.filename+test.mediaType, func(t *testing.T) {
			response := httptest.NewRecorder()
			context, _ := gin.CreateTestContext(response)
			writeDocumentPreviewHeaders(context, immutableObjectContent{filename: test.filename, mediaType: test.mediaType})
			if got := response.Header().Get("Content-Type"); got != test.want {
				t.Fatalf("Content-Type=%q want=%q", got, test.want)
			}
			if response.Header().Get("X-Content-Type-Options") != "nosniff" {
				t.Fatal("preview must retain nosniff")
			}
		})
	}
}

func TestPreviewLinkTTLByInstallationMode(t *testing.T) {
	const maxBrowserTimeout = 2_147_483_647 * time.Millisecond

	remote := config.Config{}
	if got := previewLinkTTL(remote); got != document.PreviewLinkTTL || got >= maxBrowserTimeout {
		t.Fatalf("remote previewLinkTTL() = %v, want %v (< %v)", got, document.PreviewLinkTTL, maxBrowserTimeout)
	}

	local := config.Config{LocalIdentityKey: "local-test-key"}
	if got := previewLinkTTL(local); got != document.LocalPreviewLinkTTL || got >= maxBrowserTimeout {
		t.Fatalf("local previewLinkTTL() = %v, want %v (< %v)", got, document.LocalPreviewLinkTTL, maxBrowserTimeout)
	}
}

func TestDocumentPreviewIsolatedHeadersRelaxSandboxAndRetainSafeGuards(t *testing.T) {
	response := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(response)
	writeIsolatedDocumentPreviewHeaders(context, immutableObjectContent{
		filename: "app.html", mediaType: "text/html", sha256: strings.Repeat("b", 64), sizeBytes: 128,
	})
	if csp := response.Header().Get("Content-Security-Policy"); csp != "" {
		t.Fatalf("isolated preview must omit sandbox CSP, got %q", csp)
	}
	if pp := response.Header().Get("Permissions-Policy"); pp != "" {
		t.Fatalf("isolated preview must omit blanket Permissions-Policy, got %q", pp)
	}
	for header, want := range map[string]string{
		"Content-Type":                 "text/html; charset=utf-8",
		"Referrer-Policy":              "no-referrer",
		"X-Content-Type-Options":       "nosniff",
		"Cache-Control":                "private, no-store",
		"Cross-Origin-Resource-Policy": "cross-origin",
		"Access-Control-Allow-Origin":  "null",
	} {
		if got := response.Header().Get(header); got != want {
			t.Fatalf("%s = %q, want %q", header, got, want)
		}
	}
}

func TestDedicatedListenerIsolatedPreviewHostGuard(t *testing.T) {
	dedicated := &App{cfg: config.ForTest(func(c *config.Config) {
		c.PublicWebURL = "http://localhost:3000"
		c.DocumentPreviewHTTPAddress = "127.0.0.1:41234"
		c.DocumentPreviewPublicOrigin = "http://127.0.0.1:41234"
	})}

	reqExact := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:41234/v0/document-previews/tok/index.html", nil)
	if !dedicated.dedicatedListenerServesIsolatedPreview(reqExact) {
		t.Fatal("dedicated preview listener should relax headers when Host matches DocumentPreviewPublicOrigin")
	}
	reqLocalhostAlias := httptest.NewRequest(http.MethodGet, "http://localhost:41234/v0/document-previews/tok/index.html", nil)
	if dedicated.dedicatedListenerServesIsolatedPreview(reqLocalhostAlias) {
		t.Fatal("dedicated preview listener must fail closed on hostname aliases like localhost:<preview-port>")
	}
	reqWrongPort := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:41235/v0/document-previews/tok/index.html", nil)
	if dedicated.dedicatedListenerServesIsolatedPreview(reqWrongPort) {
		t.Fatal("dedicated preview listener must fail closed on mismatched port")
	}

	remote := &App{cfg: config.ForTest(func(c *config.Config) {
		c.PublicWebURL = "https://app.example.test"
		c.DocumentPreviewHTTPAddress = "127.0.0.1:41234"
		c.DocumentPreviewPublicOrigin = "https://preview.example-usercontent.test"
	})}
	reqPreviewHost := httptest.NewRequest(http.MethodGet, "https://preview.example-usercontent.test/v0/document-previews/tok/index.html", nil)
	if !remote.dedicatedListenerServesIsolatedPreview(reqPreviewHost) {
		t.Fatal("dedicated preview listener should accept matching remote preview host")
	}
	reqPreviewDefaultPort := httptest.NewRequest(http.MethodGet, "https://preview.example-usercontent.test:443/v0/document-previews/tok/index.html", nil)
	if !remote.dedicatedListenerServesIsolatedPreview(reqPreviewDefaultPort) {
		t.Fatal("dedicated preview listener should match explicit :443 against https default port")
	}

	// Explicit default ports in DocumentPreviewPublicOrigin (:443 / :80) must
	// also match browser Host headers omitting the default port (both directions).
	remoteExplicitHTTPS := &App{cfg: config.ForTest(func(c *config.Config) {
		c.PublicWebURL = "https://app.example.test"
		c.DocumentPreviewHTTPAddress = "127.0.0.1:41234"
		c.DocumentPreviewPublicOrigin = "https://preview.example-usercontent.test:443"
	})}
	if !remoteExplicitHTTPS.dedicatedListenerServesIsolatedPreview(reqPreviewHost) {
		t.Fatal("dedicated preview listener should match bare HTTPS Host against configured :443")
	}
	remoteExplicitHTTP := &App{cfg: config.ForTest(func(c *config.Config) {
		c.PublicWebURL = "http://app.example.test"
		c.DocumentPreviewHTTPAddress = "127.0.0.1:41234"
		c.DocumentPreviewPublicOrigin = "http://preview.example-usercontent.test:80"
	})}
	reqHTTPBare := httptest.NewRequest(http.MethodGet, "http://preview.example-usercontent.test/v0/document-previews/tok/index.html", nil)
	reqHTTPPort80 := httptest.NewRequest(http.MethodGet, "http://preview.example-usercontent.test:80/v0/document-previews/tok/index.html", nil)
	if !remoteExplicitHTTP.dedicatedListenerServesIsolatedPreview(reqHTTPBare) ||
		!remoteExplicitHTTP.dedicatedListenerServesIsolatedPreview(reqHTTPPort80) {
		t.Fatal("dedicated preview listener should match HTTP :80 and bare Host in both directions")
	}
	remoteImplicitHTTP := &App{cfg: config.ForTest(func(c *config.Config) {
		c.PublicWebURL = "http://app.example.test"
		c.DocumentPreviewHTTPAddress = "127.0.0.1:41234"
		c.DocumentPreviewPublicOrigin = "http://preview.example-usercontent.test"
	})}
	if !remoteImplicitHTTP.dedicatedListenerServesIsolatedPreview(reqHTTPPort80) {
		t.Fatal("dedicated preview listener should match Host :80 against bare HTTP preview origin")
	}
	reqWebHost := httptest.NewRequest(http.MethodGet, "https://app.example.test/v0/document-previews/tok/index.html", nil)
	if remote.dedicatedListenerServesIsolatedPreview(reqWebHost) {
		t.Fatal("dedicated preview listener must fail closed when Host is the main Web host")
	}

	unisolated := &App{cfg: config.ForTest(func(c *config.Config) {
		c.PublicWebURL = "http://localhost:3000"
		c.DocumentPreviewPublicOrigin = "http://localhost:3000"
	})}
	reqSameOrigin := httptest.NewRequest(http.MethodGet, "http://localhost:3000/v0/document-previews/tok/index.html", nil)
	if unisolated.dedicatedListenerServesIsolatedPreview(reqSameOrigin) {
		t.Fatal("unisolated preview origin must fail closed to sandbox")
	}
}

func TestDocumentPreviewRoutesExposeOnlyReadOnlyPreviewAndHealth(t *testing.T) {
	gin.SetMode(gin.TestMode)
	a := &App{
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		cfg: config.ForTest(func(c *config.Config) {
			c.PublicWebURL = "http://localhost:3000"
			c.DocumentPreviewHTTPAddress = "127.0.0.1:41234"
			c.DocumentPreviewPublicOrigin = "http://127.0.0.1:41234"
		})}
	engine := a.documentPreviewRoutes()

	for _, tc := range []struct {
		method string
		path   string
		status int
	}{
		{http.MethodGet, "/healthz", http.StatusOK},
		{http.MethodHead, "/healthz", http.StatusOK},
		{http.MethodGet, "/v0/session", http.StatusNotFound},
		{http.MethodPost, "/v0/auth/login", http.StatusNotFound},
		{http.MethodGet, "/v0/rooms", http.StatusNotFound},
		{http.MethodGet, "/readyz", http.StatusNotFound},
		{http.MethodPost, "/v0/document-previews/tok/index.html", http.StatusNotFound},
		{http.MethodGet, "/v0/document-previews/tok/index.html", http.StatusNotFound},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Fatalf("%s %s status=%d want=%d", tc.method, tc.path, rec.Code, tc.status)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("%s %s unexpectedly set Access-Control-Allow-Origin=%q", tc.method, tc.path, got)
		}
		if tc.method == http.MethodGet && tc.path == "/healthz" {
			if body := strings.TrimSpace(rec.Body.String()); body != `{"status":"ok"}` {
				t.Fatalf("GET /healthz body=%q want=%q", body, `{"status":"ok"}`)
			}
		}
	}
}
