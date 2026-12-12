package imchannel

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/simplexai-labs/linger/apps/teamhub/internal/store"
	node "github.com/simplexai-labs/linger/contracts-go/nodeservicesinternal"
)

func TestWeChatBotOwnerBoundary(t *testing.T) {
	bot, err := NewWeChatBot(nil, nil, nil, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	status := node.WeChatBotOwnerRequest{Action: "status"}
	absent, err := bot.Manage(t.Context(), "tenant", "account", "human", status)
	if err != nil || absent.Available {
		t.Fatal("missing Channels endpoint exposed a bot")
	}
	key := "test-key"
	status.Key = &key
	if _, err := bot.Manage(t.Context(), "tenant", "account", "human", status); !errors.Is(err, ErrInvalid) {
		t.Fatal("status accepted a connection key")
	}
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   error
	}{
		{"forbidden", http.StatusForbidden, `{"error":{"message":"private"}}`, ErrForbidden},
		{"conflict", http.StatusConflict, `{"error":{"message":"private"}}`, ErrConflict},
		{"redirect", http.StatusTemporaryRedirect, "", ErrNodeServicesError},
		{"secret", http.StatusOK, `{"available":true,"key":"private"}`, ErrNodeServicesError},
		{"remote avatar", http.StatusOK, `{"available":true,"avatars":{"user":"https://example.org/a.png"}}`, ErrNodeServicesError},
		{"oversized", http.StatusOK, `{"available":true}` + strings.Repeat(" ", 4<<20), ErrNodeServicesError},
		{"connected", http.StatusOK, `{"available":true,"connected":true,"enabled":false,"revision":"12345678901234567890"}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/channels/wechat-bot" || r.Method != http.MethodPost || r.Header.Get("Authorization") != "Bearer internal" {
					t.Error("unexpected Channels destination")
				}
				var command node.WeChatBotNodeOwnerRequest
				if json.NewDecoder(r.Body).Decode(&command) != nil || command.Kind != "owner" ||
					command.AccountId != "account" || command.HumanId != "human" || command.TenantId != "tenant" ||
					command.Request.Key == nil || *command.Request.Key != key {
					t.Error("incorrect owner command")
				}
				w.Header().Set("Location", "/other")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			bot, err := NewWeChatBot(nil, nil, nil, nil, server.URL, "internal")
			if err != nil {
				t.Fatal(err)
			}
			result, err := bot.Manage(t.Context(), "tenant", "account", "human", node.WeChatBotOwnerRequest{Action: "connect", Key: &key})
			if !errors.Is(err, tc.want) {
				t.Fatalf("error %v, want %v", err, tc.want)
			}
			if err == nil && (!result.Available || result.Enabled == nil || *result.Enabled || result.Revision == nil || *result.Revision != "12345678901234567890") {
				t.Error("lost status or revision")
			}
		})
	}
}

func TestWeChatBotTextReceipt(t *testing.T) {
	for _, tc := range []struct {
		segments string
		files    int32
		text     string
		want     bool
	}{
		{`[{"type":"text","content":"final"}]`, 0, "final", true},
		{`[{"type":"file","content":"report.pdf"}]`, 1, "", true},
		{`[{"type":"text","content":"final"},{"type":"file","content":"report.pdf"}]`, 1, "final", true},
		{`[{"type":"text","content":"unrelated"},{"type":"file","content":"report.pdf"}]`, 1, "", false},
		{`[{"type":"text","content":"unrelated"}]`, 0, "final", false},
		{`[{"type":"file","content":"unlisted"}]`, 0, "", false},
		{`[{"type":"reference","content":"final"}]`, 0, "final", false},
	} {
		if got := matchesBotText(store.GetWeChatBotReplyRow{FileCount: tc.files, Segments: []byte(tc.segments)}, tc.text); got != tc.want {
			t.Errorf("segments %s accepted=%v, want %v", tc.segments, got, tc.want)
		}
	}
}
