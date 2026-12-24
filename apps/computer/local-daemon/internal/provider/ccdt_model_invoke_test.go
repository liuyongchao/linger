package provider

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/ccdtlink"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/native"
)

func ccdtTestInvoker(t *testing.T, env map[string]string, script string) ModelInvoker {
	return ModelInvoker{
		TempBase: t.TempDir(),
		Lookup: func(context.Context, string) (ModelInvokeRuntime, bool, error) {
			return ModelInvokeRuntime{ExecutablePath: script, Environment: env}, true, nil
		},
	}
}

func TestCCDTModelInvokeDoesNotRunTheClaudeCLI(t *testing.T) {
	result := ccdtTestInvoker(t, nil, filepath.Join(t.TempDir(), "ccdt.mjs")).Invoke(t.Context(),
		ModelInvokeRequest{RuntimeType: "ccdt", Mode: ModelInvokeText, Input: "hi"})
	if !strings.Contains(result.Reason, "CCDT is not configured") {
		t.Fatalf("outcome=%s reason=%q", result.Outcome, result.Reason)
	}
}

func TestCCDTModelInvokeOutcomes(t *testing.T) {
	for _, test := range []struct {
		reply native.CCDTModelReply
		want  string
	}{
		{native.CCDTModelReply{Text: "report", StopReason: "end_turn"}, ModelInvokeCompleted},
		{native.CCDTModelReply{StopReason: "end_turn"}, ModelInvokeFailed},
		{native.CCDTModelReply{Text: "rep", StopReason: "max_tokens"}, ModelInvokeOutputLimited},
		{native.CCDTModelReply{Text: "no", StopReason: "refusal"}, ModelInvokeFailed},
	} {
		if got := ccdtModelInvokeResult(t.Context(), t.Context(), test.reply, nil); got.Outcome != test.want {
			t.Errorf("%+v: outcome %s, want %s", test.reply, got.Outcome, test.want)
		}
	}
}

// TestCCDTModelInvokeLive makes one real call with the sign-in in
// LINGER_CCDT_LIVE_CONFIG through the ccdt LINGER_CCDT_SCRIPT and
// LINGER_CCDT_NODE name.
func TestCCDTModelInvokeLive(t *testing.T) {
	config := os.Getenv("LINGER_CCDT_LIVE_CONFIG")
	if config == "" {
		t.Skip("set LINGER_CCDT_LIVE_CONFIG to call a real CCDT service")
	}
	manager, err := ccdtlink.Open(config, nil)
	if err != nil {
		t.Fatal(err)
	}
	ccdtlink.SetDefault(manager)
	t.Cleanup(func() { ccdtlink.SetDefault(nil) })
	env := map[string]string{}
	for _, entry := range os.Environ() {
		if key, value, ok := strings.Cut(entry, "="); ok && key != "" {
			env[key] = value
		}
	}
	result := ccdtTestInvoker(t, env, os.Getenv(ccdtlink.ScriptEnv)).Invoke(t.Context(), ModelInvokeRequest{
		RuntimeType:  "ccdt",
		Model:        os.Getenv("LINGER_CCDT_LIVE_MODEL"),
		Mode:         ModelInvokeStructured,
		Instructions: "Summarize the input.",
		// As long as a day of chat, which takes several messages.
		Input:        strings.Repeat("Nothing happened in this hour.\n", 3000) + "Ann fixed the login page on Monday.",
		OutputSchema: []byte(`{"type":"object","required":["summary"],"properties":{"summary":{"type":"string"}}}`),
	})
	t.Logf("%+v", result)
	if result.Outcome != ModelInvokeCompleted || !strings.Contains(result.Text, "Ann") {
		t.Fatal("no structured reply")
	}
}
