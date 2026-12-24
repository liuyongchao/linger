package runtimesetup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/platform/artifact"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/platform/privatefs"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/native"
)

func TestSubscriptionLock(t *testing.T) {
	targets := []string{"darwin-arm64", "darwin-x64", "linux-arm64", "linux-x64", "win32-arm64", "win32-x64"}
	versions := SubscriptionVersions()
	expected := 0
	for _, kind := range provider.AllRuntimeTypes() {
		if !isSupportedRuntime(kind) {
			continue
		}
		expected++
		version := versions[kind]
		if err := native.RequireVersion(kind, version); err != nil {
			t.Fatalf("%s pin %q: %v", kind, version, err)
		}
		for _, target := range targets {
			key := kind + "/" + target
			t.Run(key, func(t *testing.T) {
				entries := subscription.Artifacts[key]
				if len(entries) != 1 {
					t.Fatalf("expected one installer, got %d", len(entries))
				}
				item := entries[0]
				if err := artifact.ValidatePublicHTTPSURL(item.URL); err != nil || !strings.Contains(item.URL, version) {
					t.Fatalf("expected a public versioned URL for %s: %s (%v)", version, item.URL, err)
				}
				digest, err := hex.DecodeString(item.Digest)
				size := map[string]int{"sha256": sha256.Size, "sha512": sha512.Size}[item.Algorithm]
				if err != nil || size == 0 || len(digest) != size || item.MaxBytes <= 0 {
					t.Fatalf("invalid %s digest or size limit", item.Algorithm)
				}
				if (item.Format != "tar" && item.Format != "binary") || !artifact.SafeArchivePath(item.Executable) ||
					strings.HasPrefix(target, "win32-") != strings.HasSuffix(item.Executable, ".exe") {
					t.Fatalf("invalid %s executable %q", item.Format, item.Executable)
				}
			})
		}
	}
	if len(versions) != expected || len(subscription.Artifacts) != expected*len(targets) {
		t.Fatal("unexpected runtime or target in subscription lock")
	}
}

func TestSubscriptionInstallPrivateAndVerified(t *testing.T) {
	dir := t.TempDir()
	src, bin := filepath.Join(dir, "runtime.go"), filepath.Join(dir, "runtime.exe")
	if err := os.WriteFile(src, []byte(`package main
import "fmt"
func main(){fmt.Println("runtime 1.2.3")}
`), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, src).CombinedOutput(); err != nil {
		t.Fatalf("build fixture: %s %v", out, err)
	}
	binary, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"codex", "claude", "antigravity"} {
		t.Run(kind, func(t *testing.T) {
			root := t.TempDir()
			parent := filepath.Join(root, "tools", kind)
			name := kind
			if kind == "antigravity" {
				name = "agy"
			}
			if runtime.GOOS == "windows" {
				name += ".exe"
			}
			if kind == "codex" {
				name = "package/vendor/test/bin/" + name
			} else if kind == "claude" {
				name = "bin/" + name
			}
			data := binary
			item := subscriptionArtifact{Algorithm: "sha256", Format: "binary", Executable: name, MaxBytes: int64(len(binary)) + 1024, Digest: fmt.Sprintf("%x", sha256.Sum256(data))}
			if kind != "claude" {
				var buf bytes.Buffer
				gz := gzip.NewWriter(&buf)
				tw := tar.NewWriter(gz)
				archiveName := name
				if name == "agy" {
					archiveName = "antigravity"
				}
				if err := tw.WriteHeader(&tar.Header{Name: archiveName, Size: int64(len(data)), Mode: 0700}); err != nil {
					t.Fatal(err)
				}
				if _, err := tw.Write(data); err != nil {
					t.Fatal(err)
				}
				if err := tw.Close(); err != nil {
					t.Fatal(err)
				}
				if err := gz.Close(); err != nil {
					t.Fatal(err)
				}
				data = buf.Bytes()
				item.Format = "tar"
				item.Algorithm = "sha512"
				item.Digest = fmt.Sprintf("%x", sha512.Sum512(data))
			}
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == "/unavailable" {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				_, _ = w.Write(data)
			}))
			defer server.Close()
			urls := []string{server.URL + "/unavailable", server.URL}
			target := filepath.Join(parent, "1.2.3")
			if err := os.MkdirAll(target, 0700); err != nil {
				t.Fatal(err)
			}
			sentinel := filepath.Join(target, "retained")
			if err := os.WriteFile(sentinel, []byte("keep"), 0600); err != nil {
				t.Fatal(err)
			}
			install := func(version string) error {
				return item.install(t.Context(), server.Client(), urls, parent, kind, version, nil, nil)
			}
			if err := install("1.2.3"); err == nil {
				t.Fatal("unowned target accepted")
			}
			if body, err := os.ReadFile(sentinel); err != nil || string(body) != "keep" {
				t.Fatal("unowned contents changed")
			}
			if err := os.RemoveAll(target); err != nil {
				t.Fatal(err)
			}
			if err := install("1.2.30"); err == nil {
				t.Fatal("mismatched version published")
			}
			if _, err := os.Lstat(filepath.Join(parent, "1.2.30")); !os.IsNotExist(err) {
				t.Fatal("unexpected target after failed verification")
			}
			var got int64
			if err := item.install(t.Context(), server.Client(), urls, parent, kind, "1.2.3", nil, func(n, _ int64) { got = n }); err != nil {
				t.Fatal(err)
			}
			if got != int64(len(data)) {
				t.Fatal("missing byte progress")
			}
			exe := provider.ResolveHarnessPaths(root, "")[kind]
			if exe != filepath.Join(parent, "1.2.3", filepath.FromSlash(name)) {
				t.Fatalf("private executable not discovered: %s", exe)
			}
			if err := install("1.2.3"); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(sentinel, []byte("keep"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(exe, []byte("broken"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := item.install(t.Context(), server.Client(), urls[:1], parent, kind, "1.2.3", nil, nil); err == nil {
				t.Fatal("unexpected repair from unavailable source")
			}
			if previous, err := os.ReadFile(exe); err != nil || string(previous) != "broken" {
				t.Fatal("failed repair changed the original")
			}
			if err := install("1.2.3"); err != nil {
				t.Fatalf("repair corrupted executable: %v", err)
			}
			if previous, err := os.ReadFile(sentinel); err != nil || string(previous) != "keep" {
				t.Fatal("repair removed unrelated files")
			}
			if err := os.Remove(filepath.Join(target, "linger-runtime.digest")); err != nil {
				t.Fatal(err)
			}
			marker := fmt.Sprintf(`{"schema":"localmodels.runtime-owned/v1","planId":"%s"}`, strings.Repeat("a", 64))
			if err := os.WriteFile(filepath.Join(target, "localmodels-runtime.json"), []byte(marker), 0600); err != nil {
				t.Fatal(err)
			}
			if err := item.install(t.Context(), server.Client(), urls[:1], parent, kind, "1.2.3", nil, nil); err != nil {
				t.Fatalf("reuse Kit runtime offline: %v", err)
			}
			if err := os.Remove(exe); err != nil {
				t.Fatal(err)
			}
			if err := install("1.2.3"); err != nil {
				t.Fatalf("repair missing legacy executable: %v", err)
			}
			item.Digest = "bad"
			if err := install("2.0.0"); err == nil {
				t.Fatal("corrupt update accepted")
			}
			if body, err := os.ReadFile(exe); err != nil || !bytes.Equal(body, binary) {
				t.Fatal("previous executable not preserved")
			}
		})
	}
}

func TestVerifySubscriptionVersionDisablesAntigravityAutoUpdate(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "check_env.go")
	binName := "check_env"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	privateDir := filepath.Join(dir, "private")
	if err := privatefs.EnsureDir(privateDir); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(privateDir, binName)
	if err := os.WriteFile(src, []byte(`package main
import (
	"fmt"
	"os"
	"runtime"
)
func main() {
	wantKey := os.Getenv("WANT_AUTO_UPDATE_KEY")
	if wantKey == "" {
		wantKey = "AGY_CLI_DISABLE_AUTO_UPDATE"
	}
	if got, want := os.Getenv(wantKey), os.Getenv("WANT_AUTO_UPDATE"); got != want {
		fmt.Fprintf(os.Stderr, "%s=%q want %q\n", wantKey, got, want)
		os.Exit(3)
	}
	if runtime.GOOS != "windows" && wantKey != "AGY_CLI_DISABLE_AUTO_UPDATE" {
		if _, exists := os.LookupEnv("AGY_CLI_DISABLE_AUTO_UPDATE"); exists {
			fmt.Fprintf(os.Stderr, "unexpected uppercase AGY_CLI_DISABLE_AUTO_UPDATE alongside %s\n", wantKey)
			os.Exit(5)
		}
	}
	if wantMarker := os.Getenv("WANT_MARKER"); wantMarker != "" && os.Getenv("LINGER_TEST_SUB_MARKER") != wantMarker {
		fmt.Fprintf(os.Stderr, "LINGER_TEST_SUB_MARKER=%q want %q\n", os.Getenv("LINGER_TEST_SUB_MARKER"), wantMarker)
		os.Exit(4)
	}
	fmt.Println("runtime 1.2.3")
}
`), 0600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, src).CombinedOutput(); err != nil {
		t.Fatalf("build env-check fixture: %s %v", out, err)
	}

	t.Run("antigravity-nil-env-inherits-and-sets-true", func(t *testing.T) {
		t.Setenv("LINGER_TEST_SUB_MARKER", "inherited-ok")
		t.Setenv("WANT_MARKER", "inherited-ok")
		t.Setenv("WANT_AUTO_UPDATE", "true")
		t.Setenv("AGY_CLI_DISABLE_AUTO_UPDATE", "")
		if err := os.Unsetenv("AGY_CLI_DISABLE_AUTO_UPDATE"); err != nil {
			t.Fatal(err)
		}
		if err := verifySubscriptionVersion(t.Context(), "antigravity", bin, "1.2.3", nil); err != nil {
			t.Fatalf("antigravity nil-env verify failed: %v", err)
		}
	})

	for _, tc := range []struct {
		name     string
		kind     string
		override map[string]string
		wantKey  string
		want     string
	}{
		{"antigravity-default", "antigravity", nil, "AGY_CLI_DISABLE_AUTO_UPDATE", "true"},
		{"antigravity-override-false", "antigravity", map[string]string{"AGY_CLI_DISABLE_AUTO_UPDATE": "false"}, "AGY_CLI_DISABLE_AUTO_UPDATE", "false"},
		{"antigravity-override-zero", "antigravity", map[string]string{"AGY_CLI_DISABLE_AUTO_UPDATE": "0"}, "AGY_CLI_DISABLE_AUTO_UPDATE", "0"},
		{"antigravity-override-mixed-case", "antigravity", map[string]string{"agy_cli_disable_auto_update": "false"}, "agy_cli_disable_auto_update", "false"},
		{"codex-unaffected", "codex", nil, "AGY_CLI_DISABLE_AUTO_UPDATE", ""},
		{"claude-unaffected", "claude", nil, "AGY_CLI_DISABLE_AUTO_UPDATE", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{
				"LINGER_TEST_SUB_MARKER": "caller-ok",
				"WANT_MARKER":            "caller-ok",
				"WANT_AUTO_UPDATE_KEY":   tc.wantKey,
				"WANT_AUTO_UPDATE":       tc.want,
			}
			for k, v := range tc.override {
				env[k] = v
			}
			original := maps.Clone(env)
			if err := verifySubscriptionVersion(t.Context(), tc.kind, bin, "1.2.3", env); err != nil {
				t.Fatalf("%s verify failed: %v", tc.name, err)
			}
			if !maps.Equal(env, original) {
				t.Fatal("verifySubscriptionVersion mutated caller env")
			}
		})
	}

	t.Run("non-antigravity-nil-env-unaffected", func(t *testing.T) {
		t.Setenv("LINGER_TEST_SUB_MARKER", "inherited-ok")
		t.Setenv("WANT_MARKER", "inherited-ok")
		t.Setenv("WANT_AUTO_UPDATE", "")
		t.Setenv("AGY_CLI_DISABLE_AUTO_UPDATE", "")
		if err := os.Unsetenv("AGY_CLI_DISABLE_AUTO_UPDATE"); err != nil {
			t.Fatal(err)
		}
		if err := verifySubscriptionVersion(t.Context(), "codex", bin, "1.2.3", nil); err != nil {
			t.Fatalf("codex nil-env verify failed: %v", err)
		}
	})

	t.Run("install-passes-antigravity-env-to-verify", func(t *testing.T) {
		data, err := os.ReadFile(bin)
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(data)
		}))
		defer server.Close()
		item := subscriptionArtifact{
			Algorithm:  "sha256",
			Digest:     fmt.Sprintf("%x", sha256.Sum256(data)),
			Format:     "binary",
			Executable: binName,
			MaxBytes:   int64(len(data)) + 1024,
		}
		parent := filepath.Join(t.TempDir(), "tools", "antigravity")
		env := map[string]string{
			"LINGER_TEST_SUB_MARKER": "install-ok",
			"WANT_MARKER":            "install-ok",
			"WANT_AUTO_UPDATE":       "true",
		}
		original := maps.Clone(env)
		if err := item.install(t.Context(), server.Client(), []string{server.URL}, parent, "antigravity", "1.2.3", env, nil); err != nil {
			t.Fatalf("install failed: %v", err)
		}
		// Second call hits the already-installed verification path.
		if err := item.install(t.Context(), server.Client(), []string{server.URL}, parent, "antigravity", "1.2.3", env, nil); err != nil {
			t.Fatalf("re-verify existing install failed: %v", err)
		}
		if !maps.Equal(env, original) {
			t.Fatal("install mutated caller env")
		}
	})
}
