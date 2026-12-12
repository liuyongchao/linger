package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestOptionalPrincipalIgnoresMissingOrMalformedSessionCookie(t *testing.T) {
	app := &App{}
	app.cfg.CookieName = "teamhub_session"
	for _, value := range []string{"", "not-hex", "00", strings.Repeat("aa", 32) + "z", strings.Repeat("bb", 33)} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
		if value != "" {
			c.Request.AddCookie(&http.Cookie{Name: app.cfg.CookieName, Value: value})
		}
		if _, ok, err := app.optionalPrincipal(c); err != nil || ok {
			t.Fatalf("invalid cookie yielded principal=%v err=%v", ok, err)
		}
	}
}
