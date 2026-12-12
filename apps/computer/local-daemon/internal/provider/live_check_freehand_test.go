package provider

import (
	"context"
	"testing"
	"time"
)

func TestFreeHandLiveCheckDoesNotLaunchInteractiveCLI(t *testing.T) {
	check := checkLive(context.Background(), RuntimeDiagnostic{Type: "freehand", ExecutablePath: "must-not-run"}, nil, "", time.Second)
	if check.Passed || check.Reply != "" || check.Message != "FreeHand live checks require an Agent Run on a macOS or Linux Computer" {
		t.Fatalf("check=%+v", check)
	}
}
