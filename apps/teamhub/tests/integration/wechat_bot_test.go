package integration_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/simplexai-labs/linger/apps/teamhub/internal/agentruntimestate"
	"github.com/simplexai-labs/linger/apps/teamhub/internal/config"
	node "github.com/simplexai-labs/linger/contracts-go/nodeservicesinternal"
	wire "github.com/simplexai-labs/linger/contracts-go/teamhubinternal"
)

func TestWeChatBotBoundRunAndDelivery(t *testing.T) {
	allowParallelIntegrationTest(t)
	testWeChatBotDelivery(t, "skill")
}

func TestWeChatBotOwnerPreview(t *testing.T) {
	allowParallelIntegrationTest(t)
	testWeChatBotDelivery(t, "preview")
}

func TestWeChatBotAutomaticDelivery(t *testing.T) {
	allowParallelIntegrationTest(t)
	for _, scenario := range []string{"automatic", "multiple", "aborted", "interrupted"} {
		t.Run(scenario, func(t *testing.T) { testWeChatBotDelivery(t, scenario) })
	}
}

func testWeChatBotDelivery(t *testing.T, scenario string) {
	ctx := t.Context()
	calls := make(chan node.WeChatBotNodeRequest, 10)
	channels := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/channels/wechat-bot" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+nodeServicesInternalToken || r.Header.Get("Cookie") != "" {
			t.Error("Channels received an incorrect credential")
		}
		var command node.WeChatBotNodeRequest
		if err := json.NewDecoder(r.Body).Decode(&command); err != nil {
			t.Error(err)
		}
		calls <- command
		if owner, err := command.AsWeChatBotNodeOwnerRequest(); err == nil && owner.Kind == "owner" {
			_, _ = io.WriteString(w, `{"available":true,"connected":true,"enabled":false}`)
			return
		}
		if agent, err := command.AsWeChatBotNodeAgentRequest(); err == nil && agent.Request.Action == "preview" {
			_, _ = io.WriteString(w, `{"status":"preview","event":{"msg_id":"mention"},"records":[{"msg_id":"one"}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"status":"none"}`)
	}))
	defer channels.Close()
	env, alice, credential, shared := newAgentCLIIdentity(t, withConfig(func(cfg *config.Config) {
		cfg.NodeServicesURL = channels.URL
	}))
	room := createDirectRoomFixture(t, env, alice, "actor_acme_official")
	code, _, data := env.request(alice, http.MethodPost, "/v0/wechat-bot", map[string]any{"action": "status"}, "")
	if code != http.StatusOK || !bytes.Contains(data, []byte(`"enabled":false`)) {
		t.Fatalf("status: %d %s", code, data)
	}
	owner, err := (<-calls).AsWeChatBotNodeOwnerRequest()
	if err != nil || owner.TenantId != acmeTenant || owner.HumanId != "actor_acme_alice" || owner.AccountId != "account_alice" {
		t.Fatal("owner did not come from the authenticated session")
	}
	code, _, _ = env.request(alice, http.MethodPost, "/v0/wechat-bot", map[string]any{"action": "status", "human_id": "other"}, "")
	if code != http.StatusBadRequest || len(calls) != 0 {
		t.Fatal("owner assertion reached Channels")
	}
	if _, err := env.pool.Exec(ctx, `
		INSERT INTO wechat_bot_binding (tenant_id,account_id,human_id,room_id,agent_id,runtime_agent_id,shared_room_id,native_account_id,connected,enabled,policy,event_cursor)
		VALUES ($1,$2,$3,$4,'actor_acme_official',$5,$6,'native',true,false,'{}','cursor')`,
		acmeTenant, owner.AccountId, owner.HumanId, room, acmeOfficialAgentManagementID, shared); err != nil {
		t.Fatal(err)
	}
	if _, err := env.pool.Exec(ctx, `INSERT INTO wechat_bot_events(native_message_id,chat_id,event,source_key,state)
		VALUES ('one','chat','{}','source','queued'), ('two','chat','{}','other','queued')`); err != nil {
		t.Fatal(err)
	}
	call := weChatBotCaller(t, env)
	const internalPath = "/internal/v1/channels/wechat-bot"
	post := wire.WeChatBotInternalRequest{
		Action: "post", TenantId: acmeTenant, AccountId: owner.AccountId, HumanId: owner.HumanId, RoomId: room,
		AgentId: "actor_acme_official", RuntimeAgentId: acmeOfficialAgentManagementID, SourceKey: "source", Text: "@official Generate a travel report",
	}
	call(internalPath, credential.AccessToken, "", "", post, http.StatusUnauthorized)
	dispatch := func(request wire.WeChatBotInternalRequest, want int) []byte {
		t.Helper()
		return call(internalPath, teamHubInternalToken, "", "", request, want)
	}
	bad := post
	bad.RoomId = shared
	dispatch(bad, http.StatusForbidden)
	bad = post
	bad.RuntimeAgentId = "other"
	dispatch(bad, http.StatusForbidden)
	runtime := agentruntimestate.New(env.pool)
	const epoch = "bot-test-epoch"
	startRuntimeEpoch(t, runtime, epoch)
	var posted wire.WeChatBotInternalResponse
	if scenario == "preview" {
		code, _, body := env.request(alice, http.MethodPost, "/v0/rooms/"+room+"/messages", map[string]any{
			"raw_message": post.Text,
			"segments": []map[string]any{
				{"type": "reference", "content": "@official", "target_type": "agent", "target": post.AgentId},
				{"type": "text", "content": " Generate a travel report"},
			},
		}, "request-preview")
		if code != http.StatusCreated {
			t.Fatalf("owner message: %d %s", code, body)
		}
		var message struct {
			ID string `json:"id"`
		}
		decode(t, body, &message)
		posted.MessageId = message.ID
	} else {
		decode(t, dispatch(post, http.StatusOK), &posted)
	}
	if posted.MessageId == "" {
		t.Fatal("no message receipt")
	}
	context, err := runtime.EnsureContext(ctx, agentruntimestate.EnsureContextInput{
		Ref: agentruntimestate.ContextRef{Kind: "meta", AgentID: acmeOfficialAgentManagementID, RoomID: room}, TargetResidency: "active",
	})
	if err != nil {
		t.Fatal(err)
	}
	contextKey := context.Context.ContextKey
	claim := func(id string) string {
		claimed, err := runtime.ClaimLocalRun(ctx, agentruntimestate.ClaimLocalRunInput{ClaimID: id, ContextKey: contextKey, Epoch: epoch})
		if err != nil {
			t.Fatal(err)
		}
		if claimed.Run == nil {
			return ""
		}
		return claimed.Run.RunID
	}
	runID := claim("claim-existing")
	if runID == "" {
		input := runtimeInput("bot-input", "trusted_turn", "room:"+room, post.Text)
		input.SourceMessageID = posted.MessageId
		if _, err = runtime.SubmitTrustedTurn(ctx, agentruntimestate.SubmitTrustedTurnInput{
			ContextKey: contextKey, Epoch: epoch, Inputs: []agentruntimestate.RuntimeInput{input},
		}); err != nil {
			t.Fatal(err)
		}
		runID = claim("claim-submitted")
	}
	opened, err := runtime.OpenRuntimeStatus(ctx, agentruntimestate.OpenStatusInput{
		ContextKey: contextKey, Epoch: epoch, LocalRunID: runID, InitialSourceIDs: []string{"room:" + room},
	})
	if err != nil || !opened.Opened {
		t.Fatalf("open Run: %+v %v", opened, err)
	}
	const agentPath = "/api/agent/v1/wechat-bot"
	preview := map[string]any{"action": "preview", "group": "room@chatroom", "day": "2026-12-13"}
	proposal := map[string]any{"action": "propose", "proposal": map[string]any{"mode": "digest"}}
	if scenario == "preview" || scenario == "skill" {
		if _, err := env.pool.Exec(ctx, "UPDATE wechat_bot_binding SET enabled=true"); err != nil {
			t.Fatal(err)
		}
	}
	if scenario == "preview" {
		call(agentPath, credential.AccessToken, shared, runID, preview, http.StatusForbidden)
		call(agentPath, credential.AccessToken, room, "unknown", preview, http.StatusForbidden)
		call(agentPath, credential.AccessToken, room, runID, map[string]any{"action": "preview", "message_ids": []string{posted.MessageId}}, http.StatusBadRequest)
		if len(calls) != 0 {
			t.Fatal("invalid preview reached Channels")
		}
		reply := call(agentPath, credential.AccessToken, room, runID, preview, http.StatusOK)
		source, err := (<-calls).AsWeChatBotNodeAgentRequest()
		if err != nil || source.RoomId != room || source.RunId != runID || !slices.Equal(source.MessageIds, []string{posted.MessageId}) ||
			source.Request.Group == nil || *source.Request.Group != preview["group"] || !bytes.Contains(reply, []byte(`"status":"preview"`)) {
			t.Fatalf("invalid preview scope: %+v %s %v", source, reply, err)
		}
		if _, err := runtime.FinishLocalRun(ctx, agentruntimestate.FinishLocalRunInput{
			ContextKey: contextKey, Epoch: epoch, RunID: runID, Terminal: json.RawMessage(`{"type":"failed","error":"test"}`),
		}); err != nil {
			t.Fatal(err)
		}
		call(agentPath, credential.AccessToken, room, runID, preview, http.StatusForbidden)
		first := runtimeInput("owner-input", "trusted_turn", "room:"+room, post.Text)
		first.SourceMessageID = posted.MessageId
		second := runtimeInput("extra-input", "trusted_turn", "", "other")
		if _, err := runtime.SubmitTrustedTurn(ctx, agentruntimestate.SubmitTrustedTurnInput{
			ContextKey: contextKey, Epoch: epoch, Inputs: []agentruntimestate.RuntimeInput{first, second},
		}); err != nil {
			t.Fatal(err)
		}
		mixed := claim("claim-mixed")
		if mixed == "" {
			t.Fatal("expected a mixed Run")
		}
		call(agentPath, credential.AccessToken, room, mixed, preview, http.StatusForbidden)
		call(agentPath, credential.AccessToken, room, mixed, proposal, http.StatusForbidden)
		if len(calls) != 0 {
			t.Fatal("inactive or mixed preview reached Channels")
		}
		return
	}
	// Native forwards the same visible text. Even before it records the
	// Message ID in its event journal, it cannot supply a structured mention.
	call(agentPath, credential.AccessToken, room, runID, preview, http.StatusForbidden)
	if scenario == "skill" {
		call(agentPath, credential.AccessToken, room, runID, proposal, http.StatusForbidden)
	}
	var replay wire.WeChatBotInternalResponse
	decode(t, dispatch(post, http.StatusOK), &replay)
	if replay.MessageId != posted.MessageId {
		t.Fatal("replayed input was posted twice")
	}
	bad = post
	bad.SourceKey = "other"
	dispatch(bad, http.StatusConflict)
	bad = post
	bad.Text = "changed"
	dispatch(bad, http.StatusConflict)
	claimRequest := map[string]any{"action": "claim"}
	call(agentPath, credential.AccessToken, shared, runID, claimRequest, http.StatusForbidden)
	call(agentPath, credential.AccessToken, room, "unknown", claimRequest, http.StatusForbidden)
	call(agentPath, credential.AccessToken, room, runID, map[string]any{"action": "claim", "message_ids": []string{posted.MessageId}}, http.StatusBadRequest)
	if len(calls) != 0 {
		t.Fatal("cross-scope call reached Channels")
	}
	call(agentPath, credential.AccessToken, room, runID, claimRequest, http.StatusOK)
	source, err := (<-calls).AsWeChatBotNodeAgentRequest()
	if err != nil || source.AgentId != acmeOfficialAgentManagementID || source.RunId != runID || source.RoomId != room || !slices.Equal(source.MessageIds, []string{posted.MessageId}) {
		t.Fatalf("incorrect Agent scope %+v", source)
	}
	const text = "Travel report"
	metadata := agentTextMessage("room:"+room, "wechat-report", text)
	if scenario == "interrupted" {
		createHumanMessage(t, env, alice, room, "An unrelated Human message", "interrupt")
	}
	if scenario == "multiple" {
		progress := agentTextMessage("room:"+room, "in-progress", "Working on your report")
		progress["continues"] = true
		if code, data := commitAgentMessageForRun(t, env, credential.AccessToken, "room", room, runID, progress); code != http.StatusOK {
			t.Fatalf("progress: %d %s", code, data)
		}
	}
	if scenario == "skill" || scenario == "multiple" {
		metadata["source_message_id"] = posted.MessageId
	}
	metadata["segments"] = []map[string]any{{"type": "text", "content": text}, {"type": "document", "upload_id": "upload_0", "mode": "file"}}
	upload := agentCommitUpload{ID: "upload_0", Filename: "report.html", Format: "html", MediaType: "text/html", Content: []byte("<html>Report</html>")}
	code, data = commitAgentMessageForRun(t, env, credential.AccessToken, "room", room, runID, metadata, upload)
	if code != http.StatusOK {
		t.Fatalf("publish: %d %s", code, data)
	}
	var receipt struct {
		MessageID string `json:"message_id"`
	}
	decode(t, data, &receipt)
	lookup := post
	lookup.Action = "resolve"
	lookup.MessageId = &posted.MessageId
	lookup.Text = ""
	if _, err := env.pool.Exec(ctx, `UPDATE wechat_bot_events SET state='ready',message_id=$1 WHERE source_key='source'`, posted.MessageId); err != nil {
		t.Fatal(err)
	}
	var pending wire.WeChatBotInternalResponse
	decode(t, dispatch(lookup, http.StatusOK), &pending)
	if pending.Completion != nil || pending.MessageId != posted.MessageId {
		t.Fatal("a running turn exposed an intermediate reply")
	}
	bad = lookup
	bad.MessageId = &receipt.MessageID
	dispatch(bad, http.StatusForbidden)
	var additional []wire.WeChatBotReply
	other := agentCommitUpload{ID: "upload_1", Filename: "notes.html", Format: "html", MediaType: "text/html", Content: []byte("<html>Notes</html>")}
	if scenario == "multiple" {
		second := agentTextMessage("room:"+room, "other-output", "Second reply")
		second["segments"] = []map[string]any{{"type": "text", "content": "Second reply"}, {"type": "document", "upload_id": other.ID, "mode": "file"}}
		code, data := commitAgentMessageForRun(t, env, credential.AccessToken, "room", room, runID, second, other)
		if code != http.StatusOK {
			t.Fatalf("second output: %d %s", code, data)
		}
		var next struct {
			MessageID string `json:"message_id"`
		}
		decode(t, data, &next)
		additional = append(additional, wire.WeChatBotReply{PublishedMessageId: next.MessageID, Text: "Second reply",
			Files: []wire.WeChatBotFile{{Name: other.Filename, Sha256: semanticDigest(other.Content), Delivery: "auto"}}})
		third := agentTextMessage("room:"+room, "third-output", "Third reply")
		code, data = commitAgentMessageForRun(t, env, credential.AccessToken, "room", room, runID, third)
		if code != http.StatusOK {
			t.Fatalf("third output: %d %s", code, data)
		}
		decode(t, data, &next)
		additional = append(additional, wire.WeChatBotReply{PublishedMessageId: next.MessageID, Text: "Third reply", Files: []wire.WeChatBotFile{}})
	}
	terminal := json.RawMessage(`{"type":"succeeded"}`)
	if scenario == "aborted" {
		terminal = json.RawMessage(`{"type":"failed","error":"test"}`)
	}
	if _, err = runtime.FinishLocalRun(ctx, agentruntimestate.FinishLocalRunInput{
		ContextKey: contextKey, Epoch: epoch, RunID: runID, Terminal: terminal,
	}); err != nil {
		t.Fatal(err)
	}
	if scenario == "multiple" {
		// A channel without support for ordered batches must not send only the first answer.
		dispatch(lookup, http.StatusForbidden)
	}
	multiple := true
	lookup.Multiple = &multiple
	if scenario == "aborted" || scenario == "interrupted" {
		dispatch(lookup, http.StatusForbidden)
		return
	}
	files := []wire.WeChatBotFile{{Name: upload.Filename, Sha256: semanticDigest(upload.Content), Delivery: "file"}}
	if scenario == "automatic" || scenario == "multiple" {
		files[0].Delivery = "auto"
		var resolved wire.WeChatBotInternalResponse
		decode(t, dispatch(lookup, http.StatusOK), &resolved)
		final := resolved.Completion
		if final == nil || final.RunId != runID || final.PublishedMessageId != receipt.MessageID || final.Text != text || !slices.Equal(final.Files, files) {
			t.Fatalf("incorrect completed reply: %+v", final)
		}
		if scenario == "multiple" {
			if final.AdditionalReplies == nil || !slices.EqualFunc(*final.AdditionalReplies, additional, func(a, b wire.WeChatBotReply) bool {
				return a.Text == b.Text && a.PublishedMessageId == b.PublishedMessageId && slices.Equal(a.Files, b.Files)
			}) {
				t.Fatalf("missing or reordered replies: %+v", final.AdditionalReplies)
			}
		} else if final.AdditionalReplies != nil {
			t.Fatal("extra replies on a single-message turn")
		}
		if _, err := env.pool.Exec(ctx, `UPDATE wechat_bot_events SET state='claimed',run_id='wrong' WHERE source_key='source'`); err != nil {
			t.Fatal(err)
		}
		dispatch(lookup, http.StatusForbidden)
	}
	manifest, _ := json.Marshal(files)
	if len(additional) != 0 {
		manifest, _ = json.Marshal(map[string]any{"files": files, "additional_replies": additional})
	}
	if _, err = env.pool.Exec(ctx, `UPDATE wechat_bot_events SET message_id=$1,published_message_id=$2,run_id=$3,final_text=$4,files=$5,state='published' WHERE source_key='source'`,
		posted.MessageId, receipt.MessageID, runID, text, manifest); err != nil {
		t.Fatal(err)
	}
	call(agentPath, credential.AccessToken, room, runID, claimRequest, http.StatusForbidden)
	result := post
	result.Action = "result"
	result.RunId = &runID
	result.MessageId = &posted.MessageId
	result.PublishedMessageId = &receipt.MessageID
	result.Text = text
	result.Files = &files
	result.SharedRoomId = &shared
	if scenario == "multiple" {
		for _, invalid := range [][]wire.WeChatBotReply{additional[:1], {additional[1], additional[0]}, {additional[0], additional[0]}} {
			tampered, _ := json.Marshal(map[string]any{"files": files, "additional_replies": invalid})
			if _, err := env.pool.Exec(ctx, `UPDATE wechat_bot_events SET files=$1 WHERE source_key='source'`, tampered); err != nil {
				t.Fatal(err)
			}
			dispatch(result, http.StatusForbidden)
		}
		if got := countRows(t, env, `SELECT count(*) FROM messages WHERE room_id=$1 AND author_actor_id='actor_acme_alice' AND message_kind='conversation'`, shared); got != 0 {
			t.Fatal("an unverified batch reached the shared Room")
		}
	}
	bad = result
	bad.SharedRoomId = &room
	dispatch(bad, http.StatusForbidden)
	bad = result
	bad.Text = "forged"
	dispatch(bad, http.StatusForbidden)
	bad = result
	bad.PublishedMessageId = &posted.MessageId
	dispatch(bad, http.StatusForbidden)
	// The Channels receipt alone is insufficient. Even matching internal
	// claims must agree with the immutable TeamHub reply and file.
	if _, err := env.pool.Exec(ctx, `UPDATE wechat_bot_events SET final_text='forged' WHERE source_key='source'`); err != nil {
		t.Fatal(err)
	}
	bad = result
	bad.Text = "forged"
	dispatch(bad, http.StatusForbidden)
	forged := slices.Clone(files)
	forged[0].Sha256 = semanticDigest([]byte("other file"))
	bad = result
	bad.Files = &forged
	fakeManifest, _ := json.Marshal(forged)
	if _, err := env.pool.Exec(ctx, `UPDATE wechat_bot_events SET final_text=$1,files=$2 WHERE source_key='source'`, text, fakeManifest); err != nil {
		t.Fatal(err)
	}
	dispatch(bad, http.StatusForbidden)
	if _, err := env.pool.Exec(ctx, `UPDATE wechat_bot_events SET files=$1,state='delivering' WHERE source_key='source'`, manifest); err != nil {
		t.Fatal(err)
	}
	expectedFiles := 1
	if scenario == "multiple" {
		expectedFiles++
	}
	for range 2 {
		var delivered wire.WeChatBotInternalResponse
		decode(t, dispatch(result, http.StatusOK), &delivered)
		if delivered.MessageId != receipt.MessageID || delivered.Files == nil || len(*delivered.Files) != expectedFiles ||
			(*delivered.Files)[0].DataBase64 != base64.StdEncoding.EncodeToString(upload.Content) {
			t.Fatal("incorrect file receipt")
		}
		if scenario == "multiple" && (*delivered.Files)[1].DataBase64 != base64.StdEncoding.EncodeToString(other.Content) {
			t.Fatal("second reply lost its attachment")
		}
	}
	if got := countRows(t, env, `SELECT count(*) FROM messages WHERE room_id=$1 AND author_actor_id='actor_acme_alice' AND message_kind='conversation'`, shared); got != 1+len(additional) {
		t.Fatalf("forward count %d", got)
	}
}

type weChatBotCall func(path, token, roomID, runID string, payload any, want int) []byte

func weChatBotCaller(t *testing.T, env *testEnv) weChatBotCall {
	ctx := t.Context()
	return func(path, token, roomID, runID string, payload any, want int) []byte {
		t.Helper()
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, env.server.URL+path, bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		if runID != "" {
			req.Header.Set("X-TeamHub-Context-Kind", "room")
			req.Header.Set("X-TeamHub-Context-Id", roomID)
			req.Header.Set("X-TeamHub-Run-Id", runID)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != want {
			t.Fatalf("%s status=%d, want=%d body=%s err=%v", path, resp.StatusCode, want, body, err)
		}
		return body
	}
}
