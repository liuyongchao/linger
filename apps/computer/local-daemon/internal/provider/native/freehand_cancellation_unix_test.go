//go:build !windows

package native

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/platform/privatefs"
)

func TestFreeHandOfficialCancellationCleanup(t *testing.T) {
	executable := os.Getenv("LINGER_TEST_FREEHAND_EXECUTABLE")
	if executable == "" {
		t.Skip("set LINGER_TEST_FREEHAND_EXECUTABLE to the official macOS/Linux executable")
	}
	for _, forced := range []bool{false, true} {
		t.Run(fmt.Sprintf("forced=%v", forced), func(t *testing.T) {
			profile, spec := freehandTestProfile(t, executable)
			var released atomic.Bool
			profile.RetainProcessTemp = func() (func() error, error) {
				return func() error { released.Store(true); return nil }, nil
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				freehandTestSSE(w, []any{freehandTestCall("printf '%s %s\\n' \"$$\" \"$PPID\" > process-pids; printf started; sleep 20; touch should-not-exist", "cancel")}, 0)
			}))
			defer server.Close()
			config, _ := json.Marshal(map[string]any{"api_base": server.URL, "provider": "openai-responses", "model": "offline", "session_titles": "off", "api_key_env": "ACP_TEST_KEY"})
			if err := privatefs.WriteFile(filepath.Join(profile.Env["FREEHAND_HOME"], "config.json"), config, false); err != nil {
				t.Fatal(err)
			}
			profile.Env["ACP_TEST_KEY"] = "offline-test"
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			run, err := (&freehandRuntime{profile: profile}).Start(ctx, "wait", spec)
			if err != nil {
				t.Fatal(err)
			}
			bashPID, parentPID := 0, 0
			defer func() {
				if bashPID > 1 {
					_ = syscall.Kill(-bashPID, syscall.SIGKILL)
					deadline := time.Now().Add(2 * time.Second)
					for !errors.Is(syscall.Kill(bashPID, 0), syscall.ESRCH) {
						if time.Now().After(deadline) {
							t.Error("fixture Bash did not exit after cleanup")
							break
						}
						time.Sleep(10 * time.Millisecond)
					}
				}
				if parentPID > 1 {
					_ = syscall.Kill(parentPID, syscall.SIGCONT)
				}
			}()
			for event := range run.Events {
				if event.Kind != EventToolProgress || !strings.Contains(event.Output, "started") || bashPID != 0 {
					continue
				}
				data, err := os.ReadFile(filepath.Join(spec.Dir, "process-pids"))
				if err != nil {
					t.Fatal(err)
				}
				if _, err := fmt.Sscanf(string(data), "%d %d", &bashPID, &parentPID); err != nil || bashPID <= 1 || parentPID <= 1 || parentPID == os.Getpid() {
					t.Fatalf("invalid fixture process identity: %q", data)
				}
				if group, err := syscall.Getpgid(bashPID); err != nil || group != bashPID {
					t.Fatalf("official Bash must own its group: group=%d error=%v", group, err)
				}
				if forced {
					if err := syscall.Kill(parentPID, syscall.SIGSTOP); err != nil {
						t.Fatal(err)
					}
				}
				cancel()
			}
			result := <-run.Outcome
			if bashPID == 0 || result.Status != statusAborted || result.ExitConfirmed == forced || result.ExitUnconfirmed != forced || released.Load() == forced {
				t.Fatalf("cancellation evidence: result=%+v bash=%d released=%v", result, bashPID, released.Load())
			}
			if forced {
				if err := syscall.Kill(bashPID, 0); err != nil {
					t.Fatalf("forced-stop fixture lost its detached Bash: %v", err)
				}
			} else if err := syscall.Kill(bashPID, 0); !errors.Is(err, syscall.ESRCH) {
				t.Fatalf("cooperative cancel left Bash alive: %v", err)
			}
			if result.ElapsedMs > (8 * time.Second).Milliseconds() {
				t.Fatalf("cancellation exceeded cleanup bound: %+v", result)
			}
		})
	}
}
