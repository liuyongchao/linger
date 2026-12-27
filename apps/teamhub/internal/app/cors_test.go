package app

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/config"
)

func TestCORSAllowsConfiguredOriginAndPreflight(t *testing.T) {
	gin.SetMode(gin.TestMode)
	a := &App{cfg: config.ForTest(func(c *config.Config) {
		c.CORSAllowedOrigins = []string{"http://localhost:3000"}
	})}
	engine := gin.New()
	engine.Use(a.cors())
	engine.POST("/v0/messages", func(c *gin.Context) { c.Status(http.StatusCreated) })

	request := httptest.NewRequest(http.MethodOptions, "/v0/messages", nil)
	request.Header.Set("Origin", "http://localhost:3000")
	request.Header.Set("Access-Control-Request-Method", http.MethodPost)
	request.Header.Set(
		"Access-Control-Request-Headers",
		"content-type, idempotency-key, x-chunk-started-at-ms, x-chunk-duration-ms, x-chunk-sha256, x-chunk-size-bytes",
	)
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)

	if response.Code != http.StatusNoContent {
		t.Fatalf("preflight status=%d want=%d", response.Code, http.StatusNoContent)
	}
	if response.Header().Get("Access-Control-Allow-Origin") != "http://localhost:3000" {
		t.Fatal("preflight did not allow configured origin")
	}
	if response.Header().Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatal("preflight did not allow credentials")
	}
	for _, header := range []string{
		"X-Chunk-Started-At-Ms",
		"X-Chunk-Duration-Ms",
		"X-Chunk-SHA256",
		"X-Chunk-Size-Bytes",
	} {
		if !headerListContains(response.Header().Get("Access-Control-Allow-Headers"), header) {
			t.Fatalf("preflight did not allow Capture header %q", header)
		}
	}
}

func headerListContains(value, target string) bool {
	for _, candidate := range strings.Split(value, ",") {
		if strings.EqualFold(strings.TrimSpace(candidate), target) {
			return true
		}
	}
	return false
}

func TestCORSAllowsArtifactRangePreflightAndExposesRangeMetadata(t *testing.T) {
	gin.SetMode(gin.TestMode)
	origin := "http://10.0.0.5:31037"
	a := &App{cfg: config.ForTest(func(c *config.Config) {
		c.CORSAllowedOrigins = []string{origin}
	})}
	engine := gin.New()
	engine.Use(a.cors())
	engine.GET("/v0/artifacts/:artifactID/content", func(c *gin.Context) {
		c.Header("Accept-Ranges", "bytes")
		c.Header("Content-Range", "bytes 0-3/8")
		c.Header("ETag", `"immutable-version"`)
		c.Status(http.StatusPartialContent)
	})

	preflight := httptest.NewRequest(http.MethodOptions, "/v0/artifacts/artifact-1/content", nil)
	preflight.Header.Set("Origin", origin)
	preflight.Header.Set("Access-Control-Request-Method", http.MethodGet)
	preflight.Header.Set("Access-Control-Request-Headers", "range, if-range")
	preflightResponse := httptest.NewRecorder()
	engine.ServeHTTP(preflightResponse, preflight)

	if preflightResponse.Code != http.StatusNoContent {
		t.Fatalf("preflight status=%d want=%d", preflightResponse.Code, http.StatusNoContent)
	}
	for _, header := range []string{"Range", "If-Range"} {
		if !headerListContains(preflightResponse.Header().Get("Access-Control-Allow-Headers"), header) {
			t.Fatalf("preflight did not allow %s", header)
		}
	}

	request := httptest.NewRequest(http.MethodGet, "/v0/artifacts/artifact-1/content", nil)
	request.Header.Set("Origin", origin)
	request.Header.Set("Range", "bytes=0-3")
	request.Header.Set("If-Range", `"immutable-version"`)
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)

	if response.Code != http.StatusPartialContent {
		t.Fatalf("range status=%d want=%d", response.Code, http.StatusPartialContent)
	}
	for _, header := range []string{"Accept-Ranges", "Content-Range", "ETag", "X-Content-SHA256"} {
		if !headerListContains(response.Header().Get("Access-Control-Expose-Headers"), header) {
			t.Fatalf("range response did not expose %s", header)
		}
	}
}

func TestCORSDoesNotAllowUnconfiguredOrigin(t *testing.T) {
	gin.SetMode(gin.TestMode)
	a := &App{cfg: config.ForTest(func(c *config.Config) {
		c.CORSAllowedOrigins = []string{"http://localhost:3000"}
	})}
	engine := gin.New()
	engine.Use(a.cors())
	engine.GET("/v0/session", func(c *gin.Context) { c.Status(http.StatusOK) })

	request := httptest.NewRequest(http.MethodGet, "/v0/session", nil)
	request.Header.Set("Origin", "http://evil.example.com")
	response := httptest.NewRecorder()
	engine.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("request status=%d want=%d", response.Code, http.StatusOK)
	}
	if response.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("unconfigured origin received CORS permission")
	}
}

func TestCORSRejectsUnconfiguredPrivateNetworkOrigins(t *testing.T) {
	gin.SetMode(gin.TestMode)
	a := &App{cfg: config.ForTest(func(c *config.Config) {
		c.CORSAllowedOrigins = []string{"http://localhost:3000", "http://127.0.0.1:3000"}
	})}
	engine := gin.New()
	engine.Use(a.cors())
	engine.GET("/v0/session", func(c *gin.Context) { c.Status(http.StatusOK) })

	for _, origin := range []string{"http://localhost:5173", "http://127.0.0.1:5173", "http://127.0.0.2:4317", "http://10.0.0.5:3000", "http://10.0.0.8:8081", "http://172.16.1.5:4173", "http://[::1]:3000"} {
		for _, method := range []string{http.MethodGet, http.MethodOptions} {
			request := httptest.NewRequest(method, "/v0/session", nil)
			request.Header.Set("Origin", origin)
			if method == http.MethodOptions {
				request.Header.Set("Access-Control-Request-Method", http.MethodGet)
				request.Header.Set("Access-Control-Request-Headers", "Authorization")
			}
			response := httptest.NewRecorder()
			engine.ServeHTTP(response, request)

			for _, header := range []string{"Access-Control-Allow-Origin", "Access-Control-Allow-Credentials"} {
				if value := response.Header().Get(header); value != "" {
					t.Errorf("%s from unconfigured origin %q received %s=%q", method, origin, header, value)
				}
			}
		}
	}
}

func TestCORSExcludesIsolatedDocumentPreviewOrigin(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name           string
		webOrigin      string
		previewOrigin  string
		allowedOrigins []string
	}{
		{
			name:           "local loopback preview port is never allowed",
			webOrigin:      "http://localhost:3000",
			previewOrigin:  "http://127.0.0.1:41234",
			allowedOrigins: []string{"http://localhost:3000", "http://127.0.0.1:3000", "http://127.0.0.1:41234"},
		},
		{
			name:           "remote isolated preview origin is stripped even if listed",
			webOrigin:      "https://app.example.test",
			previewOrigin:  "https://preview.example-usercontent.test",
			allowedOrigins: []string{"https://app.example.test", "https://preview.example-usercontent.test"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &App{cfg: config.ForTest(func(c *config.Config) {
				c.PublicWebURL = tc.webOrigin
				c.DocumentPreviewPublicOrigin = tc.previewOrigin
				c.CORSAllowedOrigins = tc.allowedOrigins
			})}
			engine := gin.New()
			engine.Use(a.cors())
			engine.GET("/v0/session", func(c *gin.Context) { c.Status(http.StatusOK) })

			for _, method := range []string{http.MethodGet, http.MethodOptions} {
				request := httptest.NewRequest(method, "/v0/session", nil)
				request.Header.Set("Origin", tc.previewOrigin)
				if method == http.MethodOptions {
					request.Header.Set("Access-Control-Request-Method", http.MethodGet)
				}
				response := httptest.NewRecorder()
				engine.ServeHTTP(response, request)
				for _, header := range []string{"Access-Control-Allow-Origin", "Access-Control-Allow-Credentials"} {
					if value := response.Header().Get(header); value != "" {
						t.Fatalf("%s from preview origin %q received %s=%q", method, tc.previewOrigin, header, value)
					}
				}
			}

			// Main Web origin must remain allowed.
			webRequest := httptest.NewRequest(http.MethodGet, "/v0/session", nil)
			webRequest.Header.Set("Origin", tc.webOrigin)
			webResponse := httptest.NewRecorder()
			engine.ServeHTTP(webResponse, webRequest)
			if got := webResponse.Header().Get("Access-Control-Allow-Origin"); got != tc.webOrigin {
				t.Fatalf("main Web origin Access-Control-Allow-Origin = %q, want %q", got, tc.webOrigin)
			}
		})
	}
}

func TestCORSBlocksAuthenticatedMutationsFromIsolatedAndOpaqueOrigins(t *testing.T) {
	gin.SetMode(gin.TestMode)
	a := &App{
		cfg: config.ForTest(func(c *config.Config) {
			c.PublicWebURL = "https://app.example.test:443"
			c.DocumentPreviewPublicOrigin = "https://preview.example.test"
			c.CORSAllowedOrigins = []string{"https://app.example.test:443", "https://preview.example.test"}
		}),
		logger: slog.New(slog.DiscardHandler),
	}
	engine := gin.New()
	engine.Use(a.requestContext(), a.cors())
	mutated := false
	engine.POST("/v0/auth/logout", func(c *gin.Context) {
		mutated = true
		c.Status(http.StatusNoContent)
	})

	// Reject explicit isolated preview origin, opaque `Origin: null` (emitted
	// by same-site form POSTs under `Referrer-Policy: no-referrer` or
	// sandboxed frames), and untrusted sibling origins when carrying a session
	// cookie, returning the standard Product API error envelope.
	for _, blockedOrigin := range []string{
		"https://preview.example.test",
		"null",
		"https://sibling.example.test",
	} {
		mutated = false
		req := httptest.NewRequest(http.MethodPost, "/v0/auth/logout", nil)
		req.Host = "app.example.test"
		req.Header.Set("Origin", blockedOrigin)
		req.AddCookie(&http.Cookie{Name: a.cfg.CookieName, Value: "session-token"})
		rec := httptest.NewRecorder()
		engine.ServeHTTP(rec, req)

		if rec.Code != http.StatusForbidden {
			t.Fatalf("POST from origin %q status = %d, want 403", blockedOrigin, rec.Code)
		}
		if mutated {
			t.Fatalf("mutating handler executed despite blocked Origin %q", blockedOrigin)
		}
		var envelope struct {
			Error struct {
				Code      string `json:"code"`
				Message   string `json:"message"`
				RequestID string `json:"request_id"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
			t.Fatalf("POST from origin %q did not return JSON error envelope: %v (%s)", blockedOrigin, err, rec.Body.String())
		}
		if envelope.Error.Code != "FORBIDDEN" || envelope.Error.RequestID == "" {
			t.Fatalf("POST from origin %q envelope = %+v, want FORBIDDEN with request_id", blockedOrigin, envelope.Error)
		}
	}

	// Main Web origin configured with explicit default port `:443` still accepts
	// browser requests sending `Origin: https://app.example.test`, including
	// when a reverse proxy rewrites Host to upstream TeamHub (`127.0.0.1:7797`).
	mutated = false
	webReq := httptest.NewRequest(http.MethodPost, "/v0/auth/logout", nil)
	webReq.Host = "127.0.0.1:7797"
	webReq.Header.Set("Origin", "https://app.example.test")
	webReq.AddCookie(&http.Cookie{Name: a.cfg.CookieName, Value: "session-token"})
	webRec := httptest.NewRecorder()
	engine.ServeHTTP(webRec, webReq)
	if webRec.Code != http.StatusNoContent || !mutated {
		t.Fatalf("proxied POST from main Web origin status = %d mutated = %v, want 204/true", webRec.Code, mutated)
	}

	// Same-origin local requests whose Host matches Origin still succeed even
	// when not explicitly listed in CORSAllowedOrigins.
	mutated = false
	sameOriginReq := httptest.NewRequest(http.MethodPost, "/v0/auth/logout", nil)
	sameOriginReq.Host = "127.0.0.1:7797"
	sameOriginReq.Header.Set("Origin", "http://127.0.0.1:7797")
	sameOriginReq.AddCookie(&http.Cookie{Name: a.cfg.CookieName, Value: "session-token"})
	sameOriginRec := httptest.NewRecorder()
	engine.ServeHTTP(sameOriginRec, sameOriginReq)
	if sameOriginRec.Code != http.StatusNoContent || !mutated {
		t.Fatalf("same-origin POST status = %d mutated = %v, want 204/true", sameOriginRec.Code, mutated)
	}
}
