package provider

import (
	"context"
	"runtime"
	"testing"
)

func TestFreeHandWindowsDiscoveryDoesNotExecute(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows platform refusal")
	}
	result, err := Discover(context.Background(), DiscoveryOptions{Runtimes: []string{"freehand"}, ConfiguredPaths: map[string]string{"freehand": "unusable"}})
	if err != nil || len(result.Diagnostics) != 1 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	diagnostic := result.Diagnostics[0]
	if diagnostic.Status != "incompatible" || diagnostic.Error == nil || diagnostic.Error.Code != "RUNTIME_PLATFORM_UNSUPPORTED" || diagnostic.ExecutablePath != "" {
		t.Fatalf("diagnostic=%+v", diagnostic)
	}
}
