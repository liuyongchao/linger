package integration_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/simplexai-labs/linger/apps/teamhub/internal/agentruntimestate"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/config"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/reminder"
	node "github.com/simplexai-labs/linger/contracts-go/nodeservicesinternal"
	wire "github.com/simplexai-labs/linger/contracts-go/teamhubinternal"
	public "github.com/simplexai-labs/linger/contracts-go/teamhubpublic"
)

type weChatGrantFixture struct {
	*testEnv
	browser                 *http.Client
	call                    weChatBotCall
	runtime                 *agentruntimestate.Service
	directory               atomic.Int32
	room, other, token, key string
}

const grantEpoch = "wechat-owner-epoch"

func newWeChatGrantFixture(t *testing.T) *weChatGrantFixture {
	t.Helper()
	f := &weChatGrantFixture{}
	channels := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/channels/wechat-bot" || r.Header.Get("Authorization") != "Bearer "+nodeServicesInternalToken || r.Header.Get("Cookie") != "" {
			t.Error("unexpected Channels request")
			http.Error(w, "invalid", http.StatusForbidden)
			return
		}
		var command node.WeChatBotNodeRequest
		if err := json.NewDecoder(r.Body).Decode(&command); err != nil {
			t.Error(err)
			return
		}
		if owner, err := command.AsWeChatBotNodeOwnerRequest(); err == nil && owner.Kind == "owner" {
			if owner.Request.Action != "directory" || owner.Request.Recent == nil || !*owner.Request.Recent ||
				owner.HumanId != "actor_acme_alice" || owner.AccountId != "account_alice" {
				t.Error("unexpected owner scope")
			}
			f.directory.Add(1)
			_, _ = io.WriteString(w, `{"available":true,"items":[{"id":"1@chatroom","kind":"group","name":"One"},
                {"id":"2@chatroom","kind":"group","name":"Two"},{"id":"friend","kind":"contact","name":"Sam"}]}`)
			return
		}
		agent, err := command.AsWeChatBotNodeAgentRequest()
		if err != nil || agent.Kind != "agent" || len(agent.MessageIds) != 1 || agent.Request.Action != "scheduled_claim" {
			t.Errorf("unexpected Agent call %+v", agent)
			http.Error(w, "invalid", http.StatusForbidden)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "claimed", "message_id": agent.MessageIds[0]})
	}))
	t.Cleanup(channels.Close)
	env, alice, credential, other := newAgentCLIIdentity(t, withConfig(func(c *config.Config) { c.NodeServicesURL = channels.URL }))
	f.testEnv, f.browser, f.token, f.other = env, alice, credential.AccessToken, other
	f.room = createDirectRoomFixture(t, env, alice, "actor_acme_official")
	f.call = weChatBotCaller(t, env)
	f.runtime = agentruntimestate.New(env.pool)
	startRuntimeEpoch(t, f.runtime, grantEpoch)
	meta, err := f.runtime.EnsureContext(t.Context(), agentruntimestate.EnsureContextInput{
		Ref: agentruntimestate.ContextRef{Kind: "meta", AgentID: acmeOfficialAgentManagementID, RoomID: f.room}, TargetResidency: "active",
	})
	if err != nil {
		t.Fatal(err)
	}
	f.key = meta.Context.ContextKey
	if f.owner(t, map[string]any{"action": "authorizations", "room_id": f.room}, http.StatusOK).Available {
		t.Fatal("an unprovisioned Direct Room offered grants")
	}
	f.exec(t, `INSERT INTO wechat_bot_binding(tenant_id,account_id,human_id,room_id,agent_id,runtime_agent_id,native_account_id,connected,enabled,policy,event_cursor)
        VALUES ($1,'account_alice','actor_acme_alice',$2,'actor_acme_official',$3,'native',true,true,'{}','original')`, acmeTenant, f.room, acmeOfficialAgentManagementID)
	return f
}

func (f *weChatGrantFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func (f *weChatGrantFixture) owner(t *testing.T, body map[string]any, want int) public.WeChatBotOwnerResponse {
	t.Helper()
	if body["room_id"] == nil {
		body["room_id"] = f.room
	}
	code, _, raw := f.request(f.browser, http.MethodPost, "/v0/wechat-bot", body, "")
	if code != want {
		t.Fatalf("owner %s status=%d want=%d %s", body["action"], code, want, raw)
	}
	var out public.WeChatBotOwnerResponse
	if code == http.StatusOK {
		decode(t, raw, &out)
	}
	return out
}

func (f *weChatGrantFixture) agent(run string, body any, want int) []byte {
	return f.call("/api/agent/v1/wechat-bot", f.token, f.room, run, body, want)
}

func (f *weChatGrantFixture) dispatch(t *testing.T, req wire.WeChatBotInternalRequest, want int) wire.WeChatBotInternalResponse {
	t.Helper()
	req.TenantId, req.AccountId, req.HumanId = acmeTenant, "account_alice", "actor_acme_alice"
	req.RoomId, req.AgentId, req.RuntimeAgentId = f.room, "actor_acme_official", acmeOfficialAgentManagementID
	raw := f.call("/internal/v1/channels/wechat-bot", teamHubInternalToken, "", "", req, want)
	var out wire.WeChatBotInternalResponse
	if want == http.StatusOK {
		decode(t, raw, &out)
	}
	return out
}

func (f *weChatGrantFixture) run(t *testing.T, id string) string {
	t.Helper()
	ctx := t.Context()
	claimed, err := f.runtime.ClaimLocalRun(ctx, agentruntimestate.ClaimLocalRunInput{ClaimID: "claim-" + id, ContextKey: f.key, Epoch: grantEpoch})
	if err == nil && claimed.Run == nil {
		input := runtimeInput("input-"+id, "trusted_turn", "room:"+f.room, "Request")
		input.SourceMessageID = id
		if _, err := f.runtime.SubmitTrustedTurn(ctx, agentruntimestate.SubmitTrustedTurnInput{
			ContextKey: f.key, Epoch: grantEpoch, Inputs: []agentruntimestate.RuntimeInput{input},
		}); err != nil {
			t.Fatal(err)
		}
		claimed, err = f.runtime.ClaimLocalRun(ctx, agentruntimestate.ClaimLocalRunInput{ClaimID: "claim-submitted-" + id, ContextKey: f.key, Epoch: grantEpoch})
	}
	if err != nil || claimed.Run == nil {
		t.Fatalf("claim: %+v %v", claimed, err)
	}
	run := claimed.Run.RunID
	opened, err := f.runtime.OpenRuntimeStatus(ctx, agentruntimestate.OpenStatusInput{
		ContextKey: f.key, Epoch: grantEpoch, LocalRunID: run, InitialSourceIDs: []string{"room:" + f.room},
	})
	if err != nil || !opened.Opened {
		t.Fatalf("open run: %+v %v", opened, err)
	}
	return run
}

func (f *weChatGrantFixture) finish(t *testing.T, run string) {
	t.Helper()
	if _, err := f.runtime.FinishLocalRun(t.Context(), agentruntimestate.FinishLocalRunInput{ContextKey: f.key,
		Epoch: grantEpoch, RunID: run, Terminal: json.RawMessage(`{"type":"succeeded"}`),
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *weChatGrantFixture) propose(t *testing.T, proposal map[string]any) (string, string) {
	t.Helper()
	source := createHumanMessage(t, f.testEnv, f.browser, f.room, "Set a schedule", "proposal-"+proposal["mode"].(string))
	run := f.run(t, source)
	request := map[string]any{"action": "propose", "proposal": proposal}
	for range 2 {
		if raw := f.agent(run, request, http.StatusOK); string(raw) != `{"status":"proposed"}` {
			t.Fatalf("Agent saw %s", raw)
		}
	}
	if f.owner(t, map[string]any{"action": "authorizations", "room_id": f.other}, http.StatusOK).Available {
		t.Fatal("unrelated Room can see grant")
	}
	out := f.owner(t, map[string]any{"action": "authorizations"}, http.StatusOK)
	if !out.Available || out.Enabled == nil || !*out.Enabled || out.Authorizations == nil || len(*out.Authorizations) != 1 || f.directory.Load() != 0 {
		t.Fatalf("unexpected pre-approval scope %+v", out)
	}
	g := (*out.Authorizations)[0]
	if g.State != "pending" || g.SourceMessageId == nil || *g.SourceMessageId != source || g.RoutineId != nil ||
		g.Targets != nil || countRows(t, f.testEnv, "SELECT count(*) FROM wechat_bot_events") != 0 {
		t.Fatalf("pending proposal did more than suggest: %+v", g)
	}
	return run, g.Id
}

func (f *weChatGrantFixture) fire(t *testing.T, routine string) {
	t.Helper()
	f.exec(t, `UPDATE wechat_bot_grants SET authorized_at=now()-interval '5 minutes' WHERE routine_id=$1`, routine)
	markReminderOverdue(t, f.testEnv, routine)
	duplicateReminderOccurrenceJob(t, f.testEnv, routine)
	fires := runReminderWorker(t, f.testEnv)
	if len(fires) != 1 || fires[0].ReminderID != routine || fires[0].MessageID != "" {
		t.Fatalf("unexpected scheduled wake %+v", fires)
	}
}

func TestWeChatBotDailyText(t *testing.T) {
	allowParallelIntegrationTest(t)
	f := newWeChatGrantFixture(t)
	const text = "  Literal message\nLine two  "
	run, id := f.propose(t, map[string]any{"mode": "text", "names": []string{"One", "Sam"}, "text": "suggestion"})
	f.agent(run, map[string]any{"action": "scheduled_claim"}, http.StatusForbidden)
	f.finish(t, run)
	if countRows(t, f.testEnv, "SELECT count(*) FROM room_reminders WHERE room_id=$1", f.room) != 0 {
		t.Fatal("proposal created a Routine")
	}
	group := map[string]any{"id": "1@chatroom", "name": "One", "kind": "group"}
	contact := map[string]any{"id": "friend", "name": "Sam", "kind": "contact"}
	approval := map[string]any{"authorization_id": id, "action": "authorize", "targets": []any{group, contact},
		"proposal": map[string]any{"mode": "text", "text": text, "time": "09:15", "timezone": "Asia/Shanghai"}}
	contact["name"] = "stale name"
	f.owner(t, approval, http.StatusConflict)
	contact["name"] = "Sam"
	out := f.owner(t, approval, http.StatusOK)
	f.owner(t, approval, http.StatusOK)
	g := (*out.Authorizations)[0]
	if g.State != "active" || g.Id != id || g.RoutineId == nil || g.Targets == nil || len(*g.Targets) != 2 ||
		g.Proposal.Text == nil || *g.Proposal.Text != text || f.directory.Load() != 2 {
		t.Fatalf("wrong approval %+v", g)
	}
	approval["targets"] = []any{group}
	f.owner(t, approval, http.StatusConflict)
	routine := *g.RoutineId
	// The repair sweep must skip an occurrence before the owner confirmed.
	fireDueRoutine(t, f.testEnv, routine)
	if countRows(t, f.testEnv, "SELECT count(*) FROM wechat_bot_events") != 0 {
		t.Fatal("replayed pre-authorization fire")
	}
	f.fire(t, routine)
	if countRows(t, f.testEnv, `SELECT count(*) FROM wechat_bot_authorized_jobs v JOIN wechat_bot_events e USING(source_key)
        WHERE v.fixed_text=$1 AND e.final_text=$1 AND e.state='published' AND e.run_id IS NULL AND e.message_id IS NULL
        AND e.event_day IS NULL AND length(v.source_key)=64 AND e.native_message_id IS NULL`, text) != 2 {
		t.Fatal("wrong per-recipient literal dispatch")
	}
	f.exec(t, "UPDATE wechat_bot_binding SET native_account_id='different'")
	if countRows(t, f.testEnv, "SELECT count(*) FROM wechat_bot_authorized_jobs") != 0 {
		t.Fatal("jobs survived changed Native account")
	}
	f.exec(t, "UPDATE wechat_bot_binding SET native_account_id='native'")
	revoke := map[string]any{"action": "revoke", "authorization_id": id, "targets": []any{contact}}
	for range 2 {
		f.owner(t, revoke, http.StatusOK)
	}
	if countRows(t, f.testEnv, `SELECT count(*) FROM wechat_bot_authorized_jobs WHERE target_id='1@chatroom'`) != 1 ||
		countRows(t, f.testEnv, `SELECT count(*) FROM wechat_bot_events WHERE state='failed' AND chat_id='friend'`) != 1 {
		t.Fatal("withdrawal lost its scope")
	}
	delete(revoke, "targets")
	f.owner(t, revoke, http.StatusOK)
	if countRows(t, f.testEnv, "SELECT count(*) FROM wechat_bot_authorized_jobs") != 0 ||
		countRows(t, f.testEnv, "SELECT count(*) FROM room_reminders WHERE id=$1 AND NOT enabled", routine) != 1 {
		t.Fatal("last withdrawal did not pause the Routine")
	}
}

func TestWeChatBotScheduledDigest(t *testing.T) {
	allowParallelIntegrationTest(t)
	f := newWeChatGrantFixture(t)
	hour, minute := 8, 0
	routine := createAgentRoutine(t, reminder.New(f.pool), f.room, "existing", reminder.Cadence{Kind: "daily", Hour: &hour, Minute: &minute, Timezone: "Asia/Shanghai"})
	ownerRun, id := f.propose(t, map[string]any{"mode": "digest", "routine_id": routine})
	first := map[string]any{"id": "1@chatroom", "name": "One", "kind": "group"}
	second := map[string]any{"id": "2@chatroom", "name": "Two", "kind": "group"}
	approval := map[string]any{"action": "authorize", "authorization_id": id, "routine_id": routine, "routine_revision": "5",
		"proposal": map[string]any{"mode": "digest", "time": "11:30", "timezone": "Asia/Shanghai"},
		"targets":  []any{first, map[string]any{"id": "friend", "name": "Sam", "kind": "contact"}}}
	f.owner(t, approval, http.StatusBadRequest)
	approval["targets"] = []any{first, second}
	f.owner(t, approval, http.StatusConflict)
	approval["routine_revision"] = "1"
	approved := f.owner(t, approval, http.StatusOK)
	g := (*approved.Authorizations)[0]
	if g.State != "active" || g.RoutineId == nil || *g.RoutineId != routine || g.RoutineRevision == nil || *g.RoutineRevision != "2" {
		t.Fatalf("did not reuse Routine: %+v", g)
	}
	f.fire(t, routine)
	var keys []string
	if err := f.pool.QueryRow(t.Context(), `SELECT array_agg(source_key ORDER BY target_id) FROM wechat_bot_authorized_jobs WHERE mode='digest'`).Scan(&keys); err != nil || len(keys) != 2 {
		t.Fatalf("scheduled sources: %v %v", keys, err)
	}
	wake := wire.WeChatBotInternalRequest{Action: "scheduled_wake", SourceKey: keys[0]}
	if f.dispatch(t, wake, http.StatusOK).MessageId != "" {
		t.Fatal("wake interrupted running conversation")
	}
	f.finish(t, ownerRun)
	source := f.dispatch(t, wake, http.StatusOK).MessageId
	if source == "" {
		t.Fatalf("no wake after conversation finished, pending Runs=%d", countRows(t, f.testEnv, "SELECT count(*) FROM agent_local_runs WHERE status IN ('queued','running')"))
	}
	if f.dispatch(t, wake, http.StatusOK).MessageId != source {
		t.Fatal("retried wake created a second input")
	}
	if countRows(t, f.testEnv, `SELECT count(*) FROM messages WHERE id=$1 AND message_kind='agent_runtime' AND fired_routine_id=$2
            AND body LIKE '%prepare --scheduled%' AND body NOT LIKE '%@chatroom%'`, source, routine) != 1 {
		t.Fatal("expected one trusted wake without a raw group ID")
	}
	next := wire.WeChatBotInternalRequest{Action: "scheduled_wake", SourceKey: keys[1]}
	if f.dispatch(t, next, http.StatusOK).MessageId != "" {
		t.Fatal("multiple wakes admitted before claim")
	}
	run := f.run(t, source)
	f.agent(run, map[string]any{"action": "propose", "proposal": map[string]any{"mode": "manage"}}, http.StatusForbidden)
	f.agent(run, map[string]any{"action": "claim"}, http.StatusForbidden)
	f.agent(run, map[string]any{"action": "scheduled_archive", "group": "2@chatroom", "source_key": keys[0], "day": "2026-01-01"}, http.StatusBadRequest)
	var claim node.WeChatBotAgentResponse
	decode(t, f.agent(run, map[string]any{"action": "scheduled_claim"}, http.StatusOK), &claim)
	if claim.MessageId == nil || *claim.MessageId != source {
		t.Fatal("claim did not carry the exact scheduled input")
	}
	f.exec(t, `UPDATE wechat_bot_events SET state='claimed',run_id=$1 WHERE source_key=$2`, run, keys[0])
	var pic bytes.Buffer
	if err := png.Encode(&pic, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	upload := agentCommitUpload{ID: "upload_0", Filename: "digest.png", Format: "binary", MediaType: "image/png", Content: pic.Bytes()}
	metadata := agentTextMessage("room:"+f.room, "scheduled-digest", "")
	metadata["source_message_id"] = source
	metadata["segments"] = []map[string]any{{"type": "document", "upload_id": upload.ID, "mode": "file"}}
	code, data := commitAgentMessageForRun(t, f.testEnv, f.token, "room", f.room, run, metadata, upload)
	if code != http.StatusOK {
		t.Fatalf("PNG commit: %d %s", code, data)
	}
	var result struct {
		ID string `json:"message_id"`
	}
	decode(t, data, &result)
	files := []wire.WeChatBotFile{{Name: upload.Filename, Sha256: semanticDigest(upload.Content), Delivery: "auto"}}
	manifest, _ := json.Marshal(files)
	f.exec(t, `UPDATE wechat_bot_events SET state='published',published_message_id=$1,final_text='',files=$2 WHERE source_key=$3`, result.ID, manifest, keys[0])
	f.finish(t, run)
	delivery := wire.WeChatBotInternalRequest{Action: "scheduled_result", SourceKey: keys[0], MessageId: &source, RunId: &run, PublishedMessageId: &result.ID, Files: &files}
	bad := delivery
	bad.SharedRoomId = &f.other
	f.dispatch(t, bad, http.StatusBadRequest)
	bad = delivery
	bad.Action = "result"
	f.dispatch(t, bad, http.StatusForbidden)
	bad = delivery
	forged := slices.Clone(files)
	forged[0].Sha256 = semanticDigest([]byte("wrong"))
	bad.Files = &forged
	f.dispatch(t, bad, http.StatusForbidden)
	recovered := f.dispatch(t, delivery, http.StatusOK)
	if recovered.Files == nil || len(*recovered.Files) != 1 || (*recovered.Files)[0].DataBase64 != base64.StdEncoding.EncodeToString(upload.Content) {
		t.Fatal("published digest was not the exact verified PNG")
	}
	// A terminal Run that failed to publish cannot block the other groups.
	abandoned := f.dispatch(t, next, http.StatusOK).MessageId
	if abandoned == "" || abandoned == source {
		t.Fatal("second group did not get its own wake")
	}
	f.finish(t, f.run(t, abandoned))
	f.dispatch(t, next, http.StatusOK)
	if countRows(t, f.testEnv, "SELECT count(*) FROM wechat_bot_events WHERE state='failed' AND message_id=$1", abandoned) != 1 {
		t.Fatal("terminal Run still blocks pending work")
	}
	f.exec(t, "UPDATE room_reminders SET revision=revision+1 WHERE id=$1", routine)
	f.dispatch(t, delivery, http.StatusForbidden)
	stale := f.owner(t, map[string]any{"action": "authorizations"}, http.StatusOK)
	if (*stale.Authorizations)[0].State != "inactive" {
		t.Fatal("changed schedule kept grant active")
	}
	f.owner(t, map[string]any{"action": "revoke", "authorization_id": id}, http.StatusOK)
	if countRows(t, f.testEnv, "SELECT count(*) FROM room_reminders WHERE id=$1 AND enabled", routine) != 1 {
		t.Fatal("withdrawal changed an unrelated newer Routine")
	}
}
