package native

import (
	"slices"
	"testing"
)

func TestCCDTInvocationDropsCredentialedProxies(t *testing.T) {
	got := withoutCredentialedProxies([]string{
		"HTTPS_PROXY=http://linger:secret@127.0.0.1:59682",
		"http_proxy=http://linger:secret@127.0.0.1:59682",
		"ALL_PROXY=http://127.0.0.1:7890",
		"PATH=C:\\Windows",
	})
	want := []string{"ALL_PROXY=http://127.0.0.1:7890", "PATH=C:\\Windows"}
	if !slices.Equal(got, want) {
		t.Fatalf("env = %q, want %q", got, want)
	}
	if withoutCredentialedProxies(nil) != nil {
		t.Fatal("nil env must stay nil so the child inherits the Daemon environment")
	}
}
