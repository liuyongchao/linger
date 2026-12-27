package app

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/config"
)

func (a *App) cors() gin.HandlerFunc {
	allowed := make(map[string]struct{}, len(a.cfg.CORSAllowedOrigins))
	for _, rawOrigin := range a.cfg.CORSAllowedOrigins {
		if parsed, err := config.ParseCORSAllowedOrigins(rawOrigin); err == nil && len(parsed) == 1 {
			allowed[parsed[0]] = struct{}{}
		} else if rawOrigin != "" {
			allowed[rawOrigin] = struct{}{}
		}
	}
	// Never grant credentialed CORS access to an isolated document preview
	// origin, even if a local or custom allowlist contains it. Also block
	// state-changing cross-origin or opaque-origin (`Origin: null`, emitted by
	// same-site form POSTs under `Referrer-Policy: no-referrer` or sandboxed
	// frames) requests carrying the session cookie.
	isolatedPreviewOrigin := ""
	if a.cfg.DocumentPreviewOriginIsIsolated() {
		if previewOrigins, err := config.ParseCORSAllowedOrigins(a.cfg.DocumentPreviewPublicOrigin); err == nil && len(previewOrigins) == 1 {
			isolatedPreviewOrigin = previewOrigins[0]
			delete(allowed, isolatedPreviewOrigin)
		}
	}
	trustedMutationOrigins := make(map[string]struct{}, len(allowed)+1)
	for origin := range allowed {
		trustedMutationOrigins[origin] = struct{}{}
	}
	if webOrigins, err := config.ParseCORSAllowedOrigins(a.cfg.PublicWebURL); err == nil && len(webOrigins) == 1 {
		if webOrigins[0] != isolatedPreviewOrigin {
			trustedMutationOrigins[webOrigins[0]] = struct{}{}
		}
	}
	rejectCrossOriginMutation := func(c *gin.Context) {
		a.writeError(c, http.StatusForbidden, "FORBIDDEN", "Cross-origin state-changing request is not allowed")
		c.Abort()
	}
	return func(c *gin.Context) {
		origin := strings.TrimSpace(c.GetHeader("Origin"))
		if origin == "" {
			c.Next()
			return
		}
		isSafeMethod := c.Request.Method == http.MethodGet ||
			c.Request.Method == http.MethodHead ||
			c.Request.Method == http.MethodOptions
		hasSessionCookie := false
		if a.cfg.CookieName != "" {
			if value, err := c.Cookie(a.cfg.CookieName); err == nil && value != "" {
				hasSessionCookie = true
			}
		}
		canonicalOrigins, err := config.ParseCORSAllowedOrigins(origin)
		if err != nil || len(canonicalOrigins) != 1 {
			if !isSafeMethod && hasSessionCookie {
				rejectCrossOriginMutation(c)
				return
			}
			c.Next()
			return
		}
		canonicalOrigin := canonicalOrigins[0]
		if isolatedPreviewOrigin != "" && canonicalOrigin == isolatedPreviewOrigin {
			if !isSafeMethod {
				rejectCrossOriginMutation(c)
				return
			}
			c.Next()
			return
		}
		if !isSafeMethod && hasSessionCookie {
			_, trusted := trustedMutationOrigins[canonicalOrigin]
			if !trusted && !originMatchesRequestAuthority(c.Request, canonicalOrigin) {
				rejectCrossOriginMutation(c)
				return
			}
		}
		_, explicitlyAllowed := allowed[canonicalOrigin]
		if !explicitlyAllowed {
			c.Next()
			return
		}
		// CORS with credentials cannot use a wildcard; only the verified exact Origin is reflected, and Vary
		// stops shared caches from reusing one Origin's allowed response for another Origin.
		c.Header("Access-Control-Allow-Origin", origin)
		c.Header("Access-Control-Allow-Credentials", "true")
		c.Header("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		c.Header(
			"Access-Control-Allow-Headers",
			"Content-Type, Idempotency-Key, If-Range, Range, X-Request-ID, X-Chunk-Started-At-Ms, X-Chunk-Duration-Ms, X-Chunk-SHA256, X-Chunk-Size-Bytes",
		)
		c.Header("Access-Control-Expose-Headers", "Accept-Ranges, Content-Range, ETag, X-Content-SHA256, Idempotent-Replay, Retry-After, X-Request-ID")
		c.Header("Access-Control-Max-Age", "600")
		c.Header("Vary", "Origin")
		if c.Request.Method == http.MethodOptions {
			c.Status(http.StatusNoContent)
			c.Abort()
			return
		}
		c.Next()
	}
}

func originMatchesRequestAuthority(r *http.Request, canonicalOrigin string) bool {
	if r == nil || !requestHostMatchesOrigin(r, canonicalOrigin) {
		return false
	}
	parsed, err := url.Parse(canonicalOrigin)
	if err != nil {
		return false
	}
	reqScheme := "http"
	if r.TLS != nil || strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https") {
		reqScheme = "https"
	}
	return strings.EqualFold(parsed.Scheme, reqScheme)
}
