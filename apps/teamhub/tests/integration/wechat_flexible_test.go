package integration_test

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/simplexai-labs/linger/apps/teamhub/internal/reminder"
)

func approvedWeChatDigest(t *testing.T, flexible bool) (*weChatGrantFixture, string) {
	t.Helper()
	f := newWeChatGrantFixture(t)
	// fire moves the due time three minutes into the past. Keep those two
	// instants on the same calendar day in the approved timezone.
	zone := "Asia/Shanghai"
	if hour := time.Now().UTC().Hour(); hour == 15 || hour == 16 {
		zone = "UTC"
	}
	hour, minute := 15, 0
	routine := createAgentRoutine(t, reminder.New(f.pool), f.room, "daily-digest", reminder.Cadence{
		Kind: "daily", Hour: &hour, Minute: &minute, Timezone: zone,
	})
	run, id := f.propose(t, map[string]any{"mode": "digest", "routine_id": routine})
	f.finish(t, run)
	proposal := map[string]any{"mode": "digest", "time": "15:00", "timezone": zone}
	if flexible {
		proposal["flexible"] = true
	}
	approval := map[string]any{
		"action": "authorize", "authorization_id": id, "routine_id": routine, "routine_revision": "1",
		"proposal": proposal,
		"targets": []any{
			map[string]any{"id": "1@chatroom", "name": "One", "kind": "group"},
			map[string]any{"id": "2@chatroom", "name": "Two", "kind": "group"},
		},
	}
	grant := (*f.owner(t, approval, http.StatusOK).Authorizations)[0]
	if grant.State != "active" || grant.RoutineId == nil || *grant.RoutineId != routine || grant.Targets == nil || len(*grant.Targets) != 2 {
		t.Fatalf("approval did not bind both groups: %+v", grant)
	}
	if !flexible {
		proposal["flexible"] = true
		f.owner(t, approval, http.StatusConflict)
	}
	return f, routine
}

func (f *weChatGrantFixture) runNow(t *testing.T, routine string) {
	t.Helper()
	code, _, raw := f.request(f.browser, http.MethodPost, "/v0/routines/"+routine+"/run", nil, "")
	if code != http.StatusOK {
		t.Fatalf("owner run status=%d: %s", code, raw)
	}
}

func (f *weChatGrantFixture) rejectRoutineAgent(t *testing.T, routine string, actions ...string) {
	t.Helper()
	for i, action := range actions {
		status, body := postAgentInRoom(t, f.testEnv, f.token, f.room, "/api/agent/v1/routines/"+action, map[string]any{
			"routine_id": routine, "invocation_id": routineInvocation(fmt.Sprintf("%02x", i)),
		})
		if status != http.StatusNotFound {
			t.Fatalf("generic Agent %s: status=%d body=%s", action, status, body)
		}
	}
}

func (f *weChatGrantFixture) checkDigestJobs(t *testing.T, routine string) {
	t.Helper()
	if countRows(t, f.testEnv, `SELECT count(*) FROM wechat_bot_events WHERE native_message_id IS NULL`) != 2 ||
		countRows(t, f.testEnv, `SELECT count(DISTINCT target_id) FROM wechat_bot_authorized_jobs
          WHERE routine_id=$1 AND mode='digest' AND target_id IN ('1@chatroom','2@chatroom')`, routine) != 2 {
		t.Fatal("expected exactly one authorized dispatch per approved group")
	}
	if countRows(t, f.testEnv, `SELECT count(*) FROM messages WHERE fired_routine_id=$1`, routine) != 0 {
		t.Fatal("manual dispatch also started a generic Agent wake")
	}
}

func TestWeChatBotFlexibleRunNow(t *testing.T) {
	allowParallelIntegrationTest(t)
	f, routine := approvedWeChatDigest(t, true)
	f.rejectRoutineAgent(t, routine, "run", "pause", "enable", "deletion")
	if countRows(t, f.testEnv, "SELECT count(*) FROM wechat_bot_events") != 0 {
		t.Fatal("untrusted Agent created a dispatch")
	}
	var next time.Time
	if err := f.pool.QueryRow(t.Context(), "SELECT next_run_at FROM room_reminders WHERE id=$1", routine).Scan(&next); err != nil {
		t.Fatal(err)
	}
	f.runNow(t, routine)
	f.checkDigestJobs(t, routine)
	f.runNow(t, routine)
	if countRows(t, f.testEnv, `SELECT count(*) FROM room_reminders WHERE id=$1 AND revision=2 AND enabled AND next_run_at=$2`, routine, next) != 1 {
		t.Fatal("manual run changed the daily schedule")
	}
	f.fire(t, routine)
	f.checkDigestJobs(t, routine)
}

func TestWeChatBotFlexibleScheduledFirst(t *testing.T) {
	allowParallelIntegrationTest(t)
	f, routine := approvedWeChatDigest(t, true)
	f.fire(t, routine)
	f.checkDigestJobs(t, routine)
	f.runNow(t, routine)
	f.checkDigestJobs(t, routine)
}

func TestWeChatBotScheduleOnlyRunNow(t *testing.T) {
	allowParallelIntegrationTest(t)
	f, routine := approvedWeChatDigest(t, false)
	f.rejectRoutineAgent(t, routine, "pause", "enable", "deletion")
	run := f.ownerTurn(t, "Check the schedule")
	status := f.digestControl(t, run, map[string]any{"operation": "status"}, http.StatusOK)
	if status.Flexible || status.RoutineId != routine {
		t.Fatal("scheduled-only consent was reported as flexible")
	}
	f.finish(t, run)
	run = f.ownerTurn(t, "Send now")
	f.digestControl(t, run, map[string]any{"operation": "send"}, http.StatusConflict)
	f.finish(t, run)
	f.runNow(t, routine)
	if countRows(t, f.testEnv, "SELECT count(*) FROM wechat_bot_events") != 0 {
		t.Fatal("scheduled-only consent silently enabled manual dispatch")
	}
	var source string
	if err := f.pool.QueryRow(t.Context(), `SELECT id FROM messages WHERE fired_routine_id=$1 AND message_kind='agent_runtime'`, routine).Scan(&source); err != nil {
		t.Fatal(err)
	}
	run = f.run(t, source)
	f.digestControl(t, run, map[string]any{"operation": "status"}, http.StatusForbidden)
	f.finish(t, run)
	f.fire(t, routine)
	if countRows(t, f.testEnv, `SELECT count(*) FROM wechat_bot_authorized_jobs WHERE routine_id=$1`, routine) != 2 {
		t.Fatal("scheduled-only grant lost the authorized daily dispatch")
	}
}

func TestWeChatBotUnrelatedRunNow(t *testing.T) {
	allowParallelIntegrationTest(t)
	f, _ := approvedWeChatDigest(t, true)
	hour, minute := 15, 0
	other := createAgentRoutine(t, reminder.New(f.pool), f.room, "unrelated", reminder.Cadence{
		Kind: "daily", Hour: &hour, Minute: &minute, Timezone: "Asia/Shanghai",
	})
	f.runNow(t, other)
	if countRows(t, f.testEnv, `SELECT count(*) FROM messages WHERE fired_routine_id=$1 AND message_kind='agent_runtime'`, other) != 1 ||
		countRows(t, f.testEnv, "SELECT count(*) FROM wechat_bot_events") != 0 {
		t.Fatal("normal Routine inherited delivery permissions from the same Room")
	}
	status, body := postAgentInRoom(t, f.testEnv, f.token, f.room, "/api/agent/v1/routines/pause", map[string]any{
		"routine_id": other, "invocation_id": routineInvocation("01"),
	})
	if status != http.StatusOK {
		t.Fatalf("could not pause unrelated Routine: %d %s", status, body)
	}
}
