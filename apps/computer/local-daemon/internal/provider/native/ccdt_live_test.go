package native

import (
	"os"
	"strings"
	"testing"
	"time"

	"context"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/ccdtlink"
)

// TestCCDTLiveProbe opens a real CCDT session when LINGER_CCDT_LIVE names the
// ccdt.mjs to run with LINGER_CCDT_NODE; ccdt uses its own sign-in.
func TestCCDTLiveProbe(t *testing.T) {
	script := os.Getenv("LINGER_CCDT_LIVE")
	if script == "" {
		t.Skip("set LINGER_CCDT_LIVE and LINGER_CCDT_NODE to probe a real CCDT service")
	}
	env := map[string]string{}
	for _, entry := range os.Environ() {
		if key, value, ok := strings.Cut(entry, "="); ok && key != "" {
			env[key] = value
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	models, err := ProbeCCDT(ctx, ccdtlink.Install{Node: os.Getenv("LINGER_CCDT_NODE"), Script: script}, env, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, model := range models {
		t.Logf("%s (%s) efforts=%v default=%v", model.ID, model.Label, model.AllowedReasoningEffort, model.IsDefault != nil)
	}
	if len(models) == 0 {
		t.Fatal("no models")
	}
}
