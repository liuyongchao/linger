package integration_test

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/config"
)

type documentPreviewSessionResponse struct {
	PreviewURL string    `json:"preview_url"`
	ExpiresAt  time.Time `json:"expires_at"`
}

type previewDocumentResponse struct {
	ID             string `json:"id"`
	CurrentVersion *struct {
		ID string `json:"id"`
	} `json:"current_version"`
}

func TestDocumentFolderPreview(t *testing.T) {
	allowParallelIntegrationTest(t)
	artifactRoot := integrationArtifactRoot(t)
	databaseURL := newIntegrationDatabase(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	application, err := newIntegrationApp(ctx, config.ForTest(func(c *config.Config) {
		c.DatabaseURL = databaseURL
		c.SessionTTL = time.Hour
		c.CookieName = "teamhub_session"
		c.ArtifactStorageRoot = artifactRoot
		c.ArtifactMaxBytes = 1 << 20
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(application.Close)
	server := httptest.NewServer(application.Handler())
	registerIntegrationServerCleanup(t, server)
	env := &testEnv{t: t, databaseURL: databaseURL, pool: pool, server: server}
	var storedPreviewTables int
	if err := pool.QueryRow(ctx, `SELECT
		(to_regclass('document_preview_sessions') IS NOT NULL)::int+
		(to_regclass('document_preview_files') IS NOT NULL)::int`).Scan(&storedPreviewTables); err != nil {
		t.Fatal(err)
	}
	if storedPreviewTables != 0 {
		t.Fatalf("stored preview tables=%d want=0", storedPreviewTables)
	}
	alice := env.login("alice", alicePassword)
	unique := strings.ReplaceAll(time.Now().Format("150405.000000000"), ".", "")

	status, _, folderBody := env.request(alice, http.MethodPost, "/v0/tenants/"+acmeTenant+"/me/document-folders",
		map[string]any{"name": "site"}, "preview-folder-"+unique)
	if status != http.StatusCreated {
		t.Fatalf("create preview Folder status=%d body=%s", status, folderBody)
	}
	var folder struct {
		ID string `json:"id"`
	}
	decode(t, folderBody, &folder)

	indexV1 := uploadPreviewDocument(t, env, alice, "preview-index-"+unique, folder.ID,
		"index.html", "text/html", []byte(`<script type="module" src="./app.js"></script>`))
	appV1 := uploadPreviewDocument(t, env, alice, "preview-app-"+unique, folder.ID,
		"app.js", "text/javascript", []byte(`document.body.textContent = "v1";`))
	_ = uploadPreviewDocument(t, env, alice, "preview-secret-"+unique, "",
		"secret.txt", "text/plain", []byte("outside preview root"))
	status, _, assetsBody := env.request(alice, http.MethodPost, "/v0/tenants/"+acmeTenant+"/me/document-folders",
		map[string]any{"name": "assets", "parent_id": folder.ID}, "preview-assets-folder-"+unique)
	if status != http.StatusCreated {
		t.Fatalf("create nested preview Folder status=%d body=%s", status, assetsBody)
	}
	var assetsFolder struct {
		ID string `json:"id"`
	}
	decode(t, assetsBody, &assetsFolder)
	_ = uploadPreviewDocument(t, env, alice, "preview-style-"+unique, assetsFolder.ID,
		"style.css", "text/css", []byte("body { color: red; }"))

	t.Run("duplicate root filenames keep the exact Message attachment entry previewable", func(t *testing.T) {
		_ = uploadPreviewDocument(t, env, alice, "preview-frontend-first-"+unique, "",
			"frontend.md", "text/markdown", []byte("# First frontend"))
		roomID := createPrivateRoom(t, env, alice, "Duplicate preview "+unique, "preview-duplicate-room-"+unique)
		upload := uploadMessageAttachment(t, alice, server.URL, roomID,
			"preview-frontend-message-upload-"+unique, "frontend.md", []byte("# Message frontend"))
		status, _, messageBody := env.request(alice, http.MethodPost, "/v0/rooms/"+roomID+"/messages", map[string]any{
			"raw_message": "Review frontend.", "segments": []map[string]any{{"type": "text", "content": "Review frontend."}},
			"attachment_upload_ids": []string{upload.ID},
		}, "preview-frontend-message-"+unique)
		if status != http.StatusCreated {
			t.Fatalf("create frontend attachment Message status=%d body=%s", status, messageBody)
		}
		var message attachmentMessageResponse
		decode(t, messageBody, &message)
		if len(message.Attachments) != 1 {
			t.Fatalf("frontend attachment Message=%s", messageBody)
		}
		status, _, previewBody := env.request(alice, http.MethodPost,
			"/v0/document-versions/"+message.Attachments[0].DocumentVersionID+"/preview-sessions", map[string]any{}, "")
		if status != http.StatusCreated {
			t.Fatalf("create duplicate-name preview Session status=%d body=%s", status, previewBody)
		}
		var session documentPreviewSessionResponse
		decode(t, previewBody, &session)
		if !strings.HasSuffix(session.PreviewURL, "/frontend.md") {
			t.Fatalf("duplicate-name preview URL=%q", session.PreviewURL)
		}
		previewURL, err := url.Parse(session.PreviewURL)
		if err != nil {
			t.Fatal(err)
		}
		status, _, content := documentPreviewContentRequest(t, server.URL+previewURL.Path, http.MethodGet, nil)
		if status != http.StatusOK || !bytes.Equal(content, []byte("# Message frontend")) {
			t.Fatalf("duplicate-name exact entry status=%d body=%q", status, content)
		}
	})

	t.Run("unrelated invalid sibling does not block a valid entry", func(t *testing.T) {
		status, _, invalidFolderBody := env.request(alice, http.MethodPost, "/v0/tenants/"+acmeTenant+"/me/document-folders",
			map[string]any{"name": "percent%2efolder"}, "preview-invalid-folder-"+unique)
		if status != http.StatusCreated {
			t.Fatalf("create invalid-path sibling Folder status=%d body=%s", status, invalidFolderBody)
		}
		var invalidFolder struct {
			ID string `json:"id"`
		}
		decode(t, invalidFolderBody, &invalidFolder)
		_ = uploadPreviewDocument(t, env, alice, "preview-invalid-child-"+unique, invalidFolder.ID,
			"ignored.txt", "text/plain", []byte("unrelated invalid sibling"))
		entry := uploadPreviewDocument(t, env, alice, "preview-safe-entry-"+unique, "",
			"safe.md", "text/markdown", []byte("# Safe entry"))
		status, _, previewBody := env.request(alice, http.MethodPost,
			"/v0/document-versions/"+entry.CurrentVersion.ID+"/preview-sessions", map[string]any{}, "")
		if status != http.StatusCreated {
			t.Fatalf("create valid-entry preview Session status=%d body=%s", status, previewBody)
		}
	})

	status, _, createBody := env.request(alice, http.MethodPost,
		"/v0/document-versions/"+indexV1.CurrentVersion.ID+"/preview-sessions", map[string]any{}, "")
	if status != http.StatusCreated {
		t.Fatalf("create preview Session status=%d body=%s", status, createBody)
	}
	var preview documentPreviewSessionResponse
	decode(t, createBody, &preview)
	previewURL, err := url.Parse(preview.PreviewURL)
	if err != nil || !preview.ExpiresAt.After(time.Now().Add(30*time.Minute)) ||
		preview.ExpiresAt.After(time.Now().Add(time.Hour+time.Minute)) ||
		!strings.HasSuffix(previewURL.Path, "/index.html") {
		t.Fatalf("invalid preview Session response=%s error=%v", createBody, err)
	}

	status, _, replacementBody := requestUnifiedDocumentVersionUpload(t, env, alice,
		appV1.ID, "preview-app-v2-"+unique, map[string]string{
			"expected_current_version_id": appV1.CurrentVersion.ID,
			"filename":                    "app.js", "representation_format": "plain_text", "media_type": "text/javascript",
		}, "app.js", []byte(`document.body.textContent = "v2";`))
	if status != http.StatusCreated {
		t.Fatalf("append app.js V2 status=%d body=%s", status, replacementBody)
	}

	previewBasePath := strings.TrimSuffix(previewURL.Path, "/index.html")
	status, headers, body := documentPreviewContentRequest(t, server.URL+previewURL.Path, http.MethodGet, nil)
	if status != http.StatusOK || !bytes.Equal(body, []byte(`<script type="module" src="./app.js"></script>`)) {
		t.Fatalf("preview entry status=%d body=%q", status, body)
	}
	assertDocumentPreviewHeaders(t, headers)
	status, headers, body = documentPreviewContentRequest(t, server.URL+previewBasePath+"/app.js", http.MethodGet, nil)
	if status != http.StatusOK || !bytes.Equal(body, []byte(`document.body.textContent = "v2";`)) {
		t.Fatalf("current dependency status=%d body=%q", status, body)
	}
	assertDocumentPreviewHeaders(t, headers)
	status, _, body = documentPreviewContentRequest(t, server.URL+previewBasePath+"/assets/style.css", http.MethodGet, nil)
	if status != http.StatusOK || !bytes.Equal(body, []byte("body { color: red; }")) {
		t.Fatalf("nested dependency status=%d body=%q", status, body)
	}
	status, _, body = documentPreviewContentRequest(t, server.URL+previewBasePath+"/app.js", http.MethodGet,
		map[string]string{"Range": "bytes=0-7"})
	if status != http.StatusPartialContent || !bytes.Equal(body, []byte("document")) {
		t.Fatalf("preview range status=%d body=%q", status, body)
	}
	for _, requestPath := range []string{
		previewBasePath + "/missing.js", previewBasePath + "/%2e%2e/secret.txt",
		previewBasePath + "/..%252fsecret.txt", previewBasePath + "/folder%5c..%5csecret.txt",
		previewBasePath + "/secret.txt", previewBasePath + "/assets",
	} {
		status, _, _ = documentPreviewContentRequest(t, server.URL+requestPath, http.MethodGet, nil)
		if status != http.StatusNotFound {
			t.Fatalf("bounded preview path %q status=%d want=404", requestPath, status)
		}
	}

	token := strings.Split(strings.TrimPrefix(previewURL.Path, "/v0/document-previews/"), "/")[0]
	encodedPayload, _, _ := strings.Cut(token, ".")
	forgedPath := strings.Replace(previewURL.Path, token, encodedPayload+".bm90LXRoZS1zaWduYXR1cmU", 1)
	status, _, _ = documentPreviewContentRequest(t, server.URL+forgedPath, http.MethodGet, nil)
	if status != http.StatusNotFound {
		t.Fatalf("forged preview status=%d want=404", status)
	}

	// A Document outside My Documents, such as one an Agent shared, previews
	// only its entry, and each request re-checks that it is still readable.
	roomID := createPrivateRoom(t, env, alice, "Shared preview "+unique, "shared-preview-"+unique)
	status, _, sharedBody := requestUnifiedDocumentMultipart(t, env, alice,
		"/v0/rooms/"+roomID+"/documents/uploads", "preview-shared-"+unique, map[string]string{
			"filename": "shared.html", "representation_format": "plain_text", "media_type": "text/html",
		}, "shared.html", []byte("shared entry"))
	if status != http.StatusCreated {
		t.Fatalf("upload shared Document status=%d body=%s", status, sharedBody)
	}
	var shared previewDocumentResponse
	decode(t, sharedBody, &shared)
	if shared.CurrentVersion == nil {
		t.Fatalf("shared Document has no Version: %s", sharedBody)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM document_placements WHERE document_id=$1`, shared.ID); err != nil {
		t.Fatal(err)
	}
	status, _, sharedPreviewBody := env.request(alice, http.MethodPost,
		"/v0/document-versions/"+shared.CurrentVersion.ID+"/preview-sessions", map[string]any{}, "")
	if status != http.StatusCreated {
		t.Fatalf("create Room upload preview status=%d body=%s", status, sharedPreviewBody)
	}
	var sharedPreview documentPreviewSessionResponse
	decode(t, sharedPreviewBody, &sharedPreview)
	sharedURL, err := url.Parse(sharedPreview.PreviewURL)
	if err != nil || !strings.HasSuffix(sharedURL.Path, "/shared.html") {
		t.Fatalf("shared entry-only URL=%q error=%v", sharedPreview.PreviewURL, err)
	}
	status, _, _ = documentPreviewContentRequest(t, server.URL+strings.TrimSuffix(sharedURL.Path, "/shared.html")+"/secret.txt", http.MethodGet, nil)
	if status != http.StatusNotFound {
		t.Fatalf("entry-only shared preview served a sibling: status=%d", status)
	}
	status, _, body = documentPreviewContentRequest(t, server.URL+sharedURL.Path, http.MethodGet, nil)
	if status != http.StatusOK || !bytes.Equal(body, []byte("shared entry")) {
		t.Fatalf("shared preview status=%d body=%q", status, body)
	}
	status, _, trashBody := env.request(alice, http.MethodDelete, "/v0/documents/"+shared.ID, nil, "preview-trash-"+unique)
	if status != http.StatusNoContent {
		t.Fatalf("trash previewed Document status=%d body=%s", status, trashBody)
	}
	status, _, _ = documentPreviewContentRequest(t, server.URL+sharedURL.Path, http.MethodGet, nil)
	if status != http.StatusNotFound {
		t.Fatalf("authority-revoked shared preview status=%d want=404", status)
	}

	t.Run("generic HTML MIME is normalized only for preview", func(t *testing.T) {
		entry := uploadPreviewDocument(t, env, alice, "preview-generic-html", "", "generic.html", "application/octet-stream", []byte("<h1>preview</h1>"))
		code, _, body := env.request(alice, http.MethodPost, "/v0/document-versions/"+entry.CurrentVersion.ID+"/preview-sessions", map[string]any{}, "")
		if code != http.StatusCreated {
			t.Fatalf("create generic HTML preview: %d %s", code, body)
		}
		var session documentPreviewSessionResponse
		decode(t, body, &session)
		previewURL, err := url.Parse(session.PreviewURL)
		if err != nil {
			t.Fatal(err)
		}
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			code, headers, content := documentPreviewContentRequest(t, server.URL+previewURL.Path, method, nil)
			if code != http.StatusOK || headers.Get("Content-Type") != "text/html; charset=utf-8" {
				t.Fatalf("%s HTML preview: status=%d headers=%v", method, code, headers)
			}
			if method == http.MethodGet && string(content) != "<h1>preview</h1>" {
				t.Fatalf("preview changed bytes: %q", content)
			}
		}
		code, headers, _ := env.request(alice, http.MethodGet, "/v0/document-versions/"+entry.CurrentVersion.ID+"/content", nil, "")
		if code != http.StatusOK || headers.Get("Content-Type") != "application/octet-stream" {
			t.Fatalf("download MIME changed: status=%d headers=%v", code, headers)
		}
	})

	t.Run("revoking the issuing session immediately invalidates preview URLs", func(t *testing.T) {
		ephemeralAlice := env.login("alice", alicePassword)
		code, _, body := env.request(ephemeralAlice, http.MethodPost,
			"/v0/document-versions/"+indexV1.CurrentVersion.ID+"/preview-sessions", map[string]any{}, "")
		if code != http.StatusCreated {
			t.Fatalf("create session-bound preview: %d %s", code, body)
		}
		var session documentPreviewSessionResponse
		decode(t, body, &session)
		ephemeralURL, err := url.Parse(session.PreviewURL)
		if err != nil {
			t.Fatal(err)
		}
		ephemeralBase := strings.TrimSuffix(ephemeralURL.Path, "/index.html")
		code, _, _ = documentPreviewContentRequest(t, server.URL+ephemeralURL.Path, http.MethodGet, nil)
		if code != http.StatusOK {
			t.Fatalf("preview before logout status=%d want=200", code)
		}
		code, _, _ = documentPreviewContentRequest(t, server.URL+ephemeralBase+"/app.js", http.MethodGet, nil)
		if code != http.StatusOK {
			t.Fatalf("sibling preview before logout status=%d want=200", code)
		}
		if code, _, logoutBody := env.request(ephemeralAlice, http.MethodPost, "/v0/auth/logout", nil, ""); code != http.StatusNoContent {
			t.Fatalf("logout status=%d body=%s", code, logoutBody)
		}
		code, _, _ = documentPreviewContentRequest(t, server.URL+ephemeralURL.Path, http.MethodGet, nil)
		if code != http.StatusNotFound {
			t.Fatalf("preview after logout status=%d want=404", code)
		}
		code, _, _ = documentPreviewContentRequest(t, server.URL+ephemeralBase+"/app.js", http.MethodGet, nil)
		if code != http.StatusNotFound {
			t.Fatalf("sibling preview after logout status=%d want=404", code)
		}
	})

	t.Run("filenames containing a literal percent sign preview cleanly without relaxing sandbox CSP", func(t *testing.T) {
		entry := uploadPreviewDocument(t, env, alice, "preview-percent-html-"+unique, "", "Q3-100%-report.html", "text/html", []byte("<h1>100%</h1>"))
		code, _, body := env.request(alice, http.MethodPost, "/v0/document-versions/"+entry.CurrentVersion.ID+"/preview-sessions", map[string]any{}, "")
		if code != http.StatusCreated {
			t.Fatalf("create percent HTML preview: %d %s", code, body)
		}
		var session documentPreviewSessionResponse
		decode(t, body, &session)
		if !strings.HasSuffix(session.PreviewURL, "/Q3-100%25-report.html") {
			t.Fatalf("percent preview URL=%q", session.PreviewURL)
		}
		previewURL, err := url.Parse(session.PreviewURL)
		if err != nil {
			t.Fatal(err)
		}
		code, headers, content := documentPreviewContentRequest(t, server.URL+previewURL.EscapedPath(), http.MethodGet, nil)
		if code != http.StatusOK || string(content) != "<h1>100%</h1>" {
			t.Fatalf("percent HTML preview: status=%d body=%q", code, content)
		}
		csp := headers.Get("Content-Security-Policy")
		if !strings.Contains(csp, "sandbox allow-scripts;") || strings.Contains(csp, "allow-same-origin") {
			t.Fatalf("unexpected preview CSP=%q", csp)
		}
	})
}

func TestDocumentPreviewDedicatedListenerIsolatesOriginAndFailsClosedOnMain(t *testing.T) {
	allowParallelIntegrationTest(t)
	artifactRoot := integrationArtifactRoot(t)
	databaseURL := newIntegrationDatabase(t)
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	previewServer := httptest.NewUnstartedServer(nil)
	previewAddr := previewServer.Listener.Addr().String()
	previewOrigin := "http://" + previewAddr
	application, err := newIntegrationApp(ctx, config.ForTest(func(c *config.Config) {
		c.DatabaseURL = databaseURL
		c.SessionTTL = time.Hour
		c.CookieName = "teamhub_session"
		c.ArtifactStorageRoot = artifactRoot
		c.ArtifactMaxBytes = 1 << 20
		c.PublicWebURL = "http://localhost:3000"
		c.CORSAllowedOrigins = []string{"http://localhost:3000", "http://127.0.0.1:3000"}
		c.DocumentPreviewHTTPAddress = previewAddr
		c.DocumentPreviewPublicOrigin = previewOrigin
	}))
	if err != nil {
		previewServer.Close()
		t.Fatal(err)
	}
	t.Cleanup(application.Close)
	mainServer := httptest.NewServer(application.Handler())
	registerIntegrationServerCleanup(t, mainServer)
	previewServer.Config.Handler = application.DocumentPreviewHandler()
	previewServer.Start()
	registerIntegrationServerCleanup(t, previewServer)

	env := &testEnv{t: t, databaseURL: databaseURL, pool: pool, server: mainServer}
	alice := env.login("alice", alicePassword)
	unique := strings.ReplaceAll(time.Now().Format("150405.000000000"), ".", "")
	entry := uploadPreviewDocument(t, env, alice, "isolated-preview-"+unique, "",
		"app.html", "text/html", []byte("<h1>browser-grade preview</h1>"))

	status, _, createBody := env.request(alice, http.MethodPost,
		"/v0/document-versions/"+entry.CurrentVersion.ID+"/preview-sessions", map[string]any{}, "")
	if status != http.StatusCreated {
		t.Fatalf("create isolated preview Session status=%d body=%s", status, createBody)
	}
	var session documentPreviewSessionResponse
	decode(t, createBody, &session)
	if !strings.HasPrefix(session.PreviewURL, previewOrigin+"/v0/document-previews/") {
		t.Fatalf("PreviewURL=%q want prefix %q", session.PreviewURL, previewOrigin+"/v0/document-previews/")
	}
	parsedURL, err := url.Parse(session.PreviewURL)
	if err != nil {
		t.Fatal(err)
	}

	// Dedicated preview listener serves un-sandboxed browser-grade headers while
	// keeping Referrer-Policy, nosniff, and no-store intact.
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		code, headers, body := documentPreviewContentRequest(t, previewServer.URL+parsedURL.Path, method, nil)
		if code != http.StatusOK {
			t.Fatalf("%s isolated preview status=%d", method, code)
		}
		if method == http.MethodGet && string(body) != "<h1>browser-grade preview</h1>" {
			t.Fatalf("isolated preview body=%q", body)
		}
		if got := headers.Get("Content-Security-Policy"); got != "" {
			t.Fatalf("%s isolated preview unexpectedly set CSP=%q", method, got)
		}
		if got := headers.Get("Permissions-Policy"); got != "" {
			t.Fatalf("%s isolated preview unexpectedly set Permissions-Policy=%q", method, got)
		}
		if headers.Get("Referrer-Policy") != "no-referrer" ||
			headers.Get("X-Content-Type-Options") != "nosniff" ||
			headers.Get("Cache-Control") != "private, no-store" ||
			headers.Get("Cross-Origin-Resource-Policy") != "cross-origin" {
			t.Fatalf("%s isolated preview missing safe guards: %v", method, headers)
		}
	}

	// Dedicated preview listener exposes /healthz and hides authenticated API routes.
	healthCode, _, _ := documentPreviewContentRequest(t, previewServer.URL+"/healthz", http.MethodGet, nil)
	if healthCode != http.StatusOK {
		t.Fatalf("preview listener /healthz status=%d want=200", healthCode)
	}
	sessionCode, _, _ := documentPreviewContentRequest(t, previewServer.URL+"/v0/session", http.MethodGet, nil)
	if sessionCode != http.StatusNotFound {
		t.Fatalf("preview listener /v0/session status=%d want=404", sessionCode)
	}

	// Dedicated preview listener fails closed when reached through a hostname
	// alias (for example localhost:<preview-port>) that does not match the
	// configured preview authority.
	_, previewPort, err := net.SplitHostPort(previewAddr)
	if err != nil {
		t.Fatal(err)
	}
	aliasReq, err := http.NewRequest(http.MethodGet, previewServer.URL+parsedURL.Path, nil)
	if err != nil {
		t.Fatal(err)
	}
	aliasReq.Host = "localhost:" + previewPort
	aliasResp, err := http.DefaultClient.Do(aliasReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = aliasResp.Body.Close()
	if aliasResp.StatusCode != http.StatusOK {
		t.Fatalf("preview listener alias host status=%d want=200", aliasResp.StatusCode)
	}
	assertDocumentPreviewHeaders(t, aliasResp.Header)

	// Replaying the preview URL against the main listener still fails closed
	// inside the opaque sandbox so it never gets same-origin privileges.
	mainCode, mainHeaders, _ := documentPreviewContentRequest(t, mainServer.URL+parsedURL.Path, http.MethodGet, nil)
	if mainCode != http.StatusOK {
		t.Fatalf("main listener replay status=%d want=200", mainCode)
	}
	assertDocumentPreviewHeaders(t, mainHeaders)

	// Main listener rejects credentialed CORS and cookie-authenticated
	// mutations from the isolated preview origin.
	corsCode, corsHeaders, _ := documentPreviewContentRequest(t, mainServer.URL+"/v0/session", http.MethodOptions, map[string]string{
		"Origin":                        previewOrigin,
		"Access-Control-Request-Method": http.MethodGet,
	})
	if corsCode == http.StatusNoContent ||
		corsHeaders.Get("Access-Control-Allow-Origin") != "" ||
		corsHeaders.Get("Access-Control-Allow-Credentials") != "" {
		t.Fatalf("main listener leaked CORS to preview origin: status=%d headers=%v", corsCode, corsHeaders)
	}
	for _, blockedOrigin := range []string{previewOrigin, "null"} {
		logoutReq, err := http.NewRequest(http.MethodPost, mainServer.URL+"/v0/auth/logout", nil)
		if err != nil {
			t.Fatal(err)
		}
		logoutReq.Header.Set("Origin", blockedOrigin)
		logoutResp, err := alice.Do(logoutReq)
		if err != nil {
			t.Fatal(err)
		}
		_ = logoutResp.Body.Close()
		if logoutResp.StatusCode != http.StatusForbidden {
			t.Fatalf("cookie-authenticated POST /v0/auth/logout from origin %q status=%d want=403", blockedOrigin, logoutResp.StatusCode)
		}
	}

	// A slash-containing entry filename stored in the same parent folder as a
	// sibling asset must keep its single-segment percent-encoded entry URL so
	// relative sibling references (`./app.js`) still resolve in the parent folder.
	slashEntry := uploadPreviewDocument(t, env, alice, "slash-entry-"+unique, "",
		"site/index.html", "text/html", []byte(`<script src="./app.js"></script>`))
	_ = uploadPreviewDocument(t, env, alice, "slash-sibling-"+unique, "",
		"app.js", "application/javascript", []byte("console.log('sibling-ok');"))
	slashStatus, _, slashCreateBody := env.request(alice, http.MethodPost,
		"/v0/document-versions/"+slashEntry.CurrentVersion.ID+"/preview-sessions", map[string]any{}, "")
	if slashStatus != http.StatusCreated {
		t.Fatalf("create slash-entry preview Session status=%d body=%s", slashStatus, slashCreateBody)
	}
	var slashSession documentPreviewSessionResponse
	decode(t, slashCreateBody, &slashSession)
	if !strings.HasSuffix(slashSession.PreviewURL, "/site%2Findex.html") {
		t.Fatalf("slash-entry PreviewURL=%q want suffix /site%%2Findex.html", slashSession.PreviewURL)
	}
	slashParsed, err := url.Parse(slashSession.PreviewURL)
	if err != nil {
		t.Fatal(err)
	}
	entryCode, _, entryBody := documentPreviewContentRequest(t, slashSession.PreviewURL, http.MethodGet, nil)
	if entryCode != http.StatusOK || string(entryBody) != `<script src="./app.js"></script>` {
		t.Fatalf("slash-entry GET status=%d body=%q", entryCode, entryBody)
	}
	siblingURL := slashParsed.ResolveReference(&url.URL{Path: "./app.js"})
	siblingCode, _, siblingBody := documentPreviewContentRequest(t, siblingURL.String(), http.MethodGet, nil)
	if siblingCode != http.StatusOK || string(siblingBody) != "console.log('sibling-ok');" {
		t.Fatalf("slash-entry sibling GET %s status=%d body=%q", siblingURL, siblingCode, siblingBody)
	}
}

func uploadPreviewDocument(
	t *testing.T,
	env *testEnv,
	client *http.Client,
	key, parentID, filename, mediaType string,
	content []byte,
) previewDocumentResponse {
	t.Helper()
	fields := map[string]string{
		"filename": filename, "representation_format": "plain_text", "media_type": mediaType,
	}
	if parentID != "" {
		fields["parent_id"] = parentID
	}
	status, _, body := requestUnifiedDocumentUpload(t, env, client, key, fields, filename, content)
	if status != http.StatusCreated {
		t.Fatalf("upload preview Document %s status=%d body=%s", filename, status, body)
	}
	var document previewDocumentResponse
	decode(t, body, &document)
	if document.ID == "" || document.CurrentVersion == nil || document.CurrentVersion.ID == "" {
		t.Fatalf("invalid preview Document: %s", body)
	}
	return document
}

func documentPreviewContentRequest(
	t *testing.T,
	requestURL, method string,
	headers map[string]string,
) (int, http.Header, []byte) {
	t.Helper()
	request, err := http.NewRequest(method, requestURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body := new(bytes.Buffer)
	if _, err := body.ReadFrom(response.Body); err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, response.Header, body.Bytes()
}

func assertDocumentPreviewHeaders(t *testing.T, headers http.Header) {
	t.Helper()
	csp := headers.Get("Content-Security-Policy")
	if headers.Get("X-Content-Type-Options") != "nosniff" ||
		headers.Get("Referrer-Policy") != "no-referrer" ||
		headers.Get("Cache-Control") != "private, no-store" ||
		headers.Get("Access-Control-Allow-Origin") != "null" ||
		headers.Get("Cross-Origin-Resource-Policy") != "cross-origin" ||
		!strings.Contains(csp, "default-src 'none'") ||
		!strings.Contains(csp, "script-src 'self'") ||
		!strings.Contains(csp, "connect-src 'self'") {
		t.Fatalf("unsafe preview headers: %v", headers)
	}
}
