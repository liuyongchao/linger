package app

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/agentauth"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/agentcredential"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/memoryclient"
	teamhubapi "github.com/simplexai-labs/linger/contracts-go/teamhubagentapi"
)

func TestAgentMeetingsListForwardsOwnerScopeAndMapsStatus(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/internal/v1/memory/entries" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		q := r.URL.Query()
		if q.Get("tenant_id") != "tenant_a" || q.Get("owner_actor_id") != "human_a" || q.Get("kind") != "meeting" || q.Get("limit") != "10" {
			t.Errorf("unexpected query: %s", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"items":[
				{
					"id":"meeting_0123456789abcdef01234567",
					"kind":"meeting",
					"path":"Meetings/2026/12/23/Meeting 10-43-00",
					"title":"Founder interview",
					"summary":"",
					"content":"",
					"date":"2026-12-23",
					"updated_at":"2026-12-23T02:45:00Z",
					"meeting":{
						"capture_id":"capture_1",
						"started_at":"2026-12-23T02:43:00Z",
						"recording_document_id":"doc_rec",
						"recording_version_id":"ver_rec",
						"recording_filename":"recording.m4a",
						"transcript_document_id":"doc_tr",
						"transcript_version_id":"ver_tr",
						"summary_ready":false,
						"summary_status":"unavailable",
						"can_regenerate":true
					}
				}
			],
			"next_cursor":"10"
		}`))
	}))
	defer upstream.Close()

	memory, err := memoryclient.New(upstream.URL, "memory-token")
	if err != nil {
		t.Fatal(err)
	}
	authSvc := &fakeMcpContextService{authorize: func(_ context.Context, token, tool string) (agentauth.Authorization, error) {
		if token != "th_agent_test" || tool != "list_meetings" {
			t.Errorf("unexpected auth call: token=%q tool=%q", token, tool)
		}
		return agentauth.Authorization{
			Principal: &agentcredential.Principal{
				CredentialID:             "cred_1",
				TenantID:                 "tenant_a",
				AgentActorID:             "agent_1",
				UserArtifactOwnerActorID: "human_a",
			},
			PersonalKnowledgeAgentID: "knowledge_1",
		}, nil
	}}
	server := &App{memory: memory, agentAuth: authSvc, logger: slog.Default()}

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/agent/v1/meetings/list", strings.NewReader(`{"limit":10}`))
	c.Request.Header.Set("Authorization", "Bearer th_agent_test")
	server.listAgentMeetings(c)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp teamhubapi.AgentMeetingListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Items) != 1 || resp.Items[0].CaptureId != "capture_1" ||
		resp.Items[0].SummaryStatus != teamhubapi.MeetingSummaryStatusUnavailable ||
		!resp.Items[0].CanRegenerate || resp.NextCursor == nil || *resp.NextCursor != "10" {
		t.Fatalf("unexpected response: %+v", resp)
	}
}

func TestAgentMeetingsRegenerateMapsAuthValidationAndErrors(t *testing.T) {
	var upstreamStatus int
	var upstreamBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/internal/v1/memory/meetings/capture_1/regenerate" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(upstreamStatus)
		_, _ = w.Write([]byte(upstreamBody))
	}))
	defer upstream.Close()

	memory, err := memoryclient.New(upstream.URL, "memory-token")
	if err != nil {
		t.Fatal(err)
	}
	var authErr error
	authSvc := &fakeMcpContextService{authorize: func(_ context.Context, _ string, tool string) (agentauth.Authorization, error) {
		if tool != "regenerate_meeting_summary" {
			t.Errorf("unexpected tool: %q", tool)
		}
		if authErr != nil {
			return agentauth.Authorization{}, authErr
		}
		return agentauth.Authorization{
			Principal: &agentcredential.Principal{
				CredentialID:             "cred_1",
				TenantID:                 "tenant_a",
				AgentActorID:             "agent_1",
				UserArtifactOwnerActorID: "human_a",
			},
			PersonalKnowledgeAgentID: "knowledge_1",
		}, nil
	}}
	server := &App{memory: memory, agentAuth: authSvc, logger: slog.Default()}

	invoke := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/agent/v1/meetings/regenerate", strings.NewReader(body))
		c.Request.Header.Set("Authorization", "Bearer th_agent_test")
		server.regenerateAgentMeetingSummary(c)
		return rec
	}

	// Auth runs before input validation.
	authErr = agentauth.ErrCredentialInvalid
	if rec := invoke(`{"capture_id":"../bad"}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status=%d want 401", rec.Code)
	}
	authErr = nil

	// Invalid capture_id rejected with 400.
	if rec := invoke(`{"capture_id":"bad.id"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid capture_id status=%d want 400", rec.Code)
	}

	// Success returns 200 with summary_status.
	upstreamStatus, upstreamBody = http.StatusOK, `{"capture_id":"capture_1","summary_status":"pending"}`
	rec := invoke(`{"capture_id":"capture_1"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"summary_status":"pending"`) {
		t.Fatalf("success status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Not found -> 404, unavailable -> 409, upstream failure -> 503.
	for _, tc := range []struct {
		upstream int
		want     int
	}{
		{http.StatusNotFound, http.StatusNotFound},
		{http.StatusConflict, http.StatusConflict},
		{http.StatusServiceUnavailable, http.StatusServiceUnavailable},
	} {
		upstreamStatus, upstreamBody = tc.upstream, `{"error":{"code":"err","message":"msg"}}`
		if rec := invoke(`{"capture_id":"capture_1"}`); rec.Code != tc.want {
			t.Fatalf("upstream %d: got %d want %d body=%s", tc.upstream, rec.Code, tc.want, rec.Body.String())
		}
	}
}
