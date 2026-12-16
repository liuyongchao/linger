package integration_test

import (
	"net/http"
	"testing"

	"github.com/simplexai-labs/linger/apps/teamhub/internal/agentruntimestate"
	agent "github.com/simplexai-labs/linger/contracts-go/teamhubagentapi"
	wire "github.com/simplexai-labs/linger/contracts-go/teamhubinternal"
)

func (f *weChatGrantFixture) ownerTurn(t *testing.T, text string) string {
	t.Helper()
	source := createHumanMessage(t, f.testEnv, f.browser, f.room, text, "digest-"+semanticDigest([]byte(text)))
	return f.run(t, source)
}

func (f *weChatGrantFixture) digestControl(t *testing.T, run string, command map[string]any, want int) *agent.WeChatBotControlResult {
	t.Helper()
	request := cloneRoutineMap(command)
	request["mode"] = "digest"
	raw := f.agent(run, map[string]any{"action": "control", "control": request}, want)
	if want != http.StatusOK {
		return nil
	}
	var response agent.WeChatBotAgentResponse
	decode(t, raw, &response)
	if response.Status != "controlled" || response.Control == nil || response.Control.Operation != command["operation"] {
		t.Fatalf("unexpected control response %s", raw)
	}
	return response.Control
}

func TestWeChatBotFlexibleLiteral(t *testing.T) {
	allowParallelIntegrationTest(t)
	f := newWeChatGrantFixture(t)
	const text = "  Verified content\nwith spacing  "
	run, id := f.propose(t, map[string]any{"mode": "text", "text": text})
	f.finish(t, run)
	result := f.owner(t, map[string]any{
		"action": "authorize", "authorization_id": id,
		"targets":  []any{map[string]any{"id": "friend", "name": "Sam", "kind": "contact"}},
		"proposal": map[string]any{"mode": "text", "text": text, "time": "15:00", "timezone": "UTC", "flexible": true},
	}, http.StatusOK)
	routine := *(*result.Authorizations)[0].RoutineId
	run = f.ownerTurn(t, "Use the exact message")
	control := map[string]any{"operation": "send", "mode": "text", "names": []string{"Sam"}}
	f.agent(run, map[string]any{"action": "control", "control": control, "text": "not approved"}, http.StatusBadRequest)
	f.agent(run, map[string]any{"action": "control", "control": control}, http.StatusOK)
	f.finish(t, run)
	f.runNow(t, routine)
	if countRows(t, f.testEnv, `SELECT count(*) FROM wechat_bot_authorized_jobs v JOIN wechat_bot_events e USING(source_key)
        WHERE v.fixed_text=$1 AND e.final_text=$1 AND e.state='published' AND e.run_id IS NULL
        AND e.chat_id='friend' AND e.message_id IS NULL`, text) != 1 {
		t.Fatal("manual delivery changed or repeated the approved text")
	}
}

func TestWeChatBotFlexibleSource(t *testing.T) {
	allowParallelIntegrationTest(t)
	f, routine := approvedWeChatDigest(t, true)
	send := map[string]any{"operation": "send", "routine_id": routine}
	f.exec(t, `INSERT INTO wechat_bot_events(native_message_id,chat_id,event,source_key,state)
  VALUES ('native','1@chatroom','{}','inbound','queued')`)
	source := f.dispatch(t, wire.WeChatBotInternalRequest{Action: "post", SourceKey: "inbound", Text: "@official Send to all groups"}, http.StatusOK).MessageId
	run := f.run(t, source)
	// A channel post can reach the Agent before Channels saves its receipt.
	f.digestControl(t, run, send, http.StatusForbidden)
	f.exec(t, `UPDATE wechat_bot_events SET message_id=$1, state='ready' WHERE source_key='inbound'`, source)
	f.digestControl(t, run, map[string]any{"operation": "status"}, http.StatusForbidden)
	f.digestControl(t, run, map[string]any{"operation": "skip_today"}, http.StatusForbidden)
	f.finish(t, run)
	source = createHumanMessage(t, f.testEnv, f.browser, f.room, "Send to my groups", "direct-mixed-input")
	direct := f.run(t, source)
	f.digestControl(t, direct, map[string]any{"operation": "status"}, http.StatusOK)
	f.finish(t, direct)
	first := runtimeInput("direct", "trusted_turn", "room:"+f.room, "Send to my groups")
	first.SourceMessageID = source
	second := runtimeInput("other", "trusted_turn", "", "Another message")
	if _, err := f.runtime.SubmitTrustedTurn(t.Context(), agentruntimestate.SubmitTrustedTurnInput{
		ContextKey: f.key, Epoch: grantEpoch, Inputs: []agentruntimestate.RuntimeInput{first, second},
	}); err != nil {
		t.Fatal(err)
	}
	mixed := f.run(t, "mixed")
	if countRows(t, f.testEnv, "SELECT count(*) FROM agent_local_run_inputs WHERE run_id=$1", mixed) < 2 {
		t.Fatal("expected mixed sources")
	}
	f.digestControl(t, mixed, send, http.StatusForbidden)
	f.finish(t, mixed)
	run = f.ownerTurn(t, "Suggest a new schedule")
	f.agent(run, map[string]any{"action": "propose", "proposal": map[string]any{"mode": "digest", "flexible": true}}, http.StatusBadRequest)
	f.finish(t, run)
	if countRows(t, f.testEnv, "SELECT count(*) FROM wechat_bot_events WHERE native_message_id IS NULL") != 0 {
		t.Fatal("untrusted command enqueued a dispatch")
	}
}

func TestWeChatBotFlexibleClock(t *testing.T) {
	allowParallelIntegrationTest(t)
	f, routine := approvedWeChatDigest(t, true)
	run := f.ownerTurn(t, "Change the daily clock")
	change := map[string]any{"operation": "daily_at", "time": "11:15"}
	for range 2 {
		c := f.digestControl(t, run, change, http.StatusOK)
		if !c.Flexible || c.RoutineId != routine || c.Time != "11:15" {
			t.Fatalf("incorrect daily clock: %+v", c)
		}
	}
	f.digestControl(t, run, map[string]any{"operation": "send"}, http.StatusConflict)
	f.finish(t, run)
	f.digestControl(t, run, change, http.StatusForbidden)
	if countRows(t, f.testEnv, `SELECT count(*) FROM wechat_bot_active_grants g
 JOIN room_reminders r ON g.routine_id=r.id
 WHERE r.id=$1 AND r.revision=3 AND r.hour=11 AND r.minute=15 AND g.proposal->>'time'='11:15'`, routine) != 1 {
		t.Fatal("daily edit lost the original authorization or applied twice")
	}
	run = f.ownerTurn(t, "Skip today")
	f.digestControl(t, run, map[string]any{"operation": "skip_today"}, http.StatusOK)
	f.finish(t, run)
	if countRows(t, f.testEnv, `SELECT count(*) FROM room_reminders WHERE id=$1 AND enabled
  AND (next_run_at AT TIME ZONE timezone)::date=(now() AT TIME ZONE timezone)::date+1
  AND to_char(next_run_at AT TIME ZONE timezone,'HH24:MI')='11:15'`, routine) != 1 {
		t.Fatal("skipping today did not preserve tomorrow's schedule")
	}
	run = f.ownerTurn(t, "Check skipped recipients")
	for _, op := range []string{"status", "makeup"} {
		result := f.digestControl(t, run, map[string]any{"operation": op}, http.StatusOK)
		for _, outcome := range result.Outcomes {
			if outcome.State != "skipped" {
				t.Fatalf("unexpected %s after a skip: %+v", op, outcome)
			}
		}
	}
	f.finish(t, run)
	run = f.ownerTurn(t, "Move only today")
	f.digestControl(t, run, map[string]any{"operation": "today_at", "time": "23:30"}, http.StatusOK)
	f.finish(t, run)
	if countRows(t, f.testEnv, `SELECT count(*) FROM room_reminders WHERE id=$1 AND hour=11 AND minute=15
  AND (next_run_at AT TIME ZONE timezone)::date=(now() AT TIME ZONE timezone)::date
  AND to_char(next_run_at AT TIME ZONE timezone,'HH24:MI')='23:30'`, routine) != 1 ||
		countRows(t, f.testEnv, "SELECT count(*) FROM wechat_bot_events") != 0 {
		t.Fatal("a one-day change altered the cadence or sent immediately")
	}
}

func TestWeChatBotFlexibleTargets(t *testing.T) {
	allowParallelIntegrationTest(t)
	f, routine := approvedWeChatDigest(t, true)
	run := f.ownerTurn(t, "Send only to One")
	one := map[string]any{"operation": "send", "names": []string{"One"}}
	for range 2 {
		c := f.digestControl(t, run, one, http.StatusOK)
		if len(c.Outcomes) != 1 || c.Outcomes[0].Name != "One" || c.Outcomes[0].State != "queued" {
			t.Fatalf("wrong recipient or progress: %+v", c.Outcomes)
		}
	}
	f.finish(t, run)
	run = f.ownerTurn(t, "Send to Two and Unknown")
	f.digestControl(t, run, map[string]any{"operation": "send", "names": []string{"Two", "Unknown"}}, http.StatusConflict)
	f.finish(t, run)
	if countRows(t, f.testEnv, `SELECT count(*) FROM wechat_bot_authorized_jobs WHERE target_id='1@chatroom'`) != 1 ||
		countRows(t, f.testEnv, `SELECT count(*) FROM wechat_bot_events`) != 1 {
		t.Fatal("selection widened, partially matched, or replayed twice")
	}
	f.fire(t, routine)
	f.checkDigestJobs(t, routine)
	f.exec(t, `UPDATE wechat_bot_grants SET targets=jsonb_set(targets,'{1,name}','"One"') WHERE routine_id=$1`, routine)
	run = f.ownerTurn(t, "Which One")
	f.digestControl(t, run, one, http.StatusConflict)
	f.finish(t, run)
}

func TestWeChatBotFlexibleReceipts(t *testing.T) {
	allowParallelIntegrationTest(t)
	f, routine := approvedWeChatDigest(t, true)
	f.runNow(t, routine)
	f.exec(t, `UPDATE wechat_bot_events SET state=CASE chat_id WHEN '1@chatroom' THEN 'delivered' ELSE 'failed' END`)
	f.exec(t, `INSERT INTO wechat_bot_receipts(source_key,part,native_id,confirmed)
  SELECT source_key,0,'confirmed',true FROM wechat_bot_events WHERE chat_id='1@chatroom'`)
	run := f.ownerTurn(t, "Catch up")
	c := f.digestControl(t, run, map[string]any{"operation": "makeup"}, http.StatusOK)
	if len(c.Outcomes) != 2 || c.Outcomes[0].State != "delivered" || c.Outcomes[1].State != "queued" {
		t.Fatalf("wrong makeup report: %+v", c.Outcomes)
	}
	f.finish(t, run)
	if countRows(t, f.testEnv, "SELECT count(*) FROM wechat_bot_events WHERE state='queued' AND chat_id='2@chatroom'") != 1 ||
		countRows(t, f.testEnv, "SELECT count(*) FROM wechat_bot_events WHERE chat_id='1@chatroom'") != 1 {
		t.Fatal("makeup should retry only the target without a receipt")
	}
	f.exec(t, `INSERT INTO wechat_bot_receipts(source_key,part)
    SELECT source_key,0 FROM wechat_bot_events WHERE state='queued' AND chat_id='2@chatroom'`)
	f.exec(t, `UPDATE wechat_bot_events SET state='failed' WHERE state='queued' AND chat_id='2@chatroom'`)
	run = f.ownerTurn(t, "Repeat Two")
	f.digestControl(t, run, map[string]any{"operation": "resend", "names": []string{"Two"}}, http.StatusConflict)
	f.finish(t, run)
	run = f.ownerTurn(t, "Repeat One")
	repeat := map[string]any{"operation": "resend", "names": []string{"One"}}
	for range 2 {
		f.digestControl(t, run, repeat, http.StatusOK)
	}
	f.finish(t, run)
	run = f.ownerTurn(t, "Catch up again")
	c = f.digestControl(t, run, map[string]any{"operation": "makeup"}, http.StatusOK)
	if len(c.Outcomes) != 2 || c.Outcomes[1].State != "uncertain" {
		t.Fatalf("unconfirmed receipt was lost: %+v", c.Outcomes)
	}
	f.finish(t, run)
	if countRows(t, f.testEnv, "SELECT count(*) FROM wechat_bot_events WHERE state='queued'") != 1 ||
		countRows(t, f.testEnv, "SELECT count(*) FROM wechat_bot_events WHERE state='queued' AND chat_id='1@chatroom'") != 1 {
		t.Fatal("repeat must only requeue the named target once and skip uncertain receipts")
	}
}
