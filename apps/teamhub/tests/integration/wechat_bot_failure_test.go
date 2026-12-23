package integration_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"testing"

	"github.com/simplexai-labs/linger/apps/teamhub/internal/config"
	wire "github.com/simplexai-labs/linger/contracts-go/teamhubinternal"
)

func TestWeChatBotDeliveryFailureNotice(t *testing.T) {
	serialIntegrationTest(t, serialProcessLogger)
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	ctx := t.Context()
	env, alice, _, _ := newAgentCLIIdentity(t, withConfig(func(*config.Config) {}))
	room := createDirectRoomFixture(t, env, alice, "actor_acme_official")
	var human, account string
	if err := env.pool.QueryRow(ctx, `SELECT r.direct_human_actor_id, a.account_id FROM rooms r JOIN actors a ON a.id=r.direct_human_actor_id WHERE r.id=$1`, room).Scan(&human, &account); err != nil {
		t.Fatal(err)
	}
	// Disconnected: a failure caused by that must still be announced.
	if _, err := env.pool.Exec(ctx, `INSERT INTO wechat_bot_binding (tenant_id,account_id,human_id,room_id,agent_id,runtime_agent_id,shared_room_id,native_account_id,connected,enabled,policy,event_cursor)
		VALUES ($1,$2,$3,$4,'actor_acme_official',$5,'','native',false,false,'{}','cursor')`, acmeTenant, account, human, room, acmeOfficialAgentManagementID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.pool.Exec(ctx, `INSERT INTO wechat_bot_events(native_message_id,chat_id,event,source_key,state,final_text) VALUES
		('one','team@chatroom','{}','group','failed','secret chat body'),
		('two','friend','{}','private','uncertain',NULL),
		('three','team@chatroom','{}','sent','delivered',NULL)`); err != nil {
		t.Fatal(err)
	}
	call := weChatBotCaller(t, env)
	request := func(action, source string) wire.WeChatBotInternalRequest {
		return wire.WeChatBotInternalRequest{Action: wire.WeChatBotInternalRequestAction(action), TenantId: acmeTenant, AccountId: account, HumanId: human,
			RoomId: room, AgentId: "actor_acme_official", RuntimeAgentId: acmeOfficialAgentManagementID, SourceKey: source}
	}
	send := func(r wire.WeChatBotInternalRequest, status int, want string) {
		t.Helper()
		body := call("/internal/v1/channels/wechat-bot", teamHubInternalToken, "", "", r, status)
		if want != "" && !bytes.Contains(body, []byte(`"code":"`+want+`"`)) {
			t.Fatalf("want code %s: %s", want, body)
		}
	}
	failed := func(source, failure, code string) wire.WeChatBotInternalRequest {
		r := request("delivery_failed", source)
		reason := wire.WeChatBotInternalRequestFailure(failure)
		r.Failure = &reason
		if code != "" {
			r.FailureCode = &code
		}
		return r
	}
	for range 2 {
		send(failed("group", "check_rejected", "reply_text_mismatch"), http.StatusOK, "")
		send(failed("private", "send_unconfirmed", ""), http.StatusOK, "")
	}
	send(failed("sent", "expired", ""), http.StatusForbidden, "failed_job_not_found")

	rows, err := env.pool.Query(ctx, `SELECT notice::text FROM messages WHERE room_id=$1 AND message_kind='room_notice' AND notice->>'type'='wechat_delivery_failed' ORDER BY notice->>'delivery_id'`, room)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var notices []map[string]any
	for rows.Next() {
		var raw string
		var notice map[string]any
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(raw), &notice); err != nil {
			t.Fatal(err)
		}
		notices = append(notices, notice)
	}
	if len(notices) != 2 || notices[0]["delivery_id"] != "group" || notices[0]["group"] != true || notices[0]["reason"] != "check_rejected" ||
		notices[0]["code"] != "reply_text_mismatch" || notices[1]["group"] != false {
		t.Fatalf("notices: %v", notices)
	}
	// The Room timeline must still serve a Room that holds these notices.
	code, _, data := env.request(alice, http.MethodGet, "/v0/rooms/"+room+"/messages", nil, "")
	if code != http.StatusOK || !bytes.Contains(data, []byte(`"wechat_delivery_failed"`)) || bytes.Contains(data, []byte("secret chat body")) {
		t.Fatalf("timeline: %d %s", code, data)
	}

	logs.Reset()
	published := "published"
	result := request("result", "group")
	result.MessageId, result.RunId, result.PublishedMessageId, result.Files = &published, &published, &published, &[]wire.WeChatBotFile{}
	result.Text = "secret chat body"
	send(result, http.StatusForbidden, "job_not_found")
	var entry map[string]any
	for _, line := range bytes.Split(logs.Bytes(), []byte("\n")) {
		if bytes.Contains(line, []byte("wechat_bot.dispatch_rejected")) {
			if err := json.Unmarshal(line, &entry); err != nil {
				t.Fatal(err)
			}
		}
	}
	for field, want := range map[string]any{"action": "result", "status": float64(403), "reason": "job_not_found", "source_key": "group", "message_id": "published", "run_id": "published"} {
		if entry[field] != want {
			t.Errorf("log %s = %v, want %v", field, entry[field], want)
		}
	}
	if bytes.Contains(logs.Bytes(), []byte("secret chat body")) || bytes.Contains(logs.Bytes(), []byte(teamHubInternalToken)) {
		t.Fatal("log holds chat text or a token")
	}
}
