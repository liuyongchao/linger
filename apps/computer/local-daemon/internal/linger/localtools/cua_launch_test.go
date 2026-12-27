package localtools

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCuaLaunchConfig(t *testing.T) {
	t.Parallel()

	t.Run("windows passes direct and legacy-mcp flags with service env", func(t *testing.T) {
		dir := t.TempDir()
		themeDir := filepath.Join(dir, "cursor-themes")
		if err := os.MkdirAll(themeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(themeDir, lingerCursorThemeFile), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		cuaPath := filepath.Join(dir, "cua-driver.exe")

		args, env := cuaLaunchConfig("windows", cuaPath, "", []string{"BASE=1"})
		wantArgs := []string{"mcp", "--direct", "--legacy-mcp"}
		if !slices.Equal(args, wantArgs) {
			t.Fatalf("windows args = %v, want %v", args, wantArgs)
		}
		for _, wantEnv := range []string{
			"BASE=1",
			"CUA_DRIVER_WINDOW_CHANGE_TIMEOUT_MS=0",
			"CUA_TELEMETRY_ENABLED=false",
			"CUA_DRIVER_RS_UPDATE_CHECK=0",
			"CUA_DRIVER_CURSOR_THEME_DIR=" + themeDir,
		} {
			if !slices.Contains(env, wantEnv) {
				t.Fatalf("windows env %v missing %q", env, wantEnv)
			}
		}
	})

	t.Run("darwin passes socket and embedded env", func(t *testing.T) {
		args, env := cuaLaunchConfig("darwin", "/opt/cua/cua-driver", "/tmp/cua.sock", []string{"BASE=1"})
		wantArgs := []string{"mcp", "--socket", "/tmp/cua.sock"}
		if !slices.Equal(args, wantArgs) {
			t.Fatalf("darwin args = %v, want %v", args, wantArgs)
		}
		for _, wantEnv := range []string{
			"BASE=1",
			"CUA_DRIVER_EMBEDDED=1",
			"CUA_TELEMETRY_ENABLED=false",
			"CUA_DRIVER_RS_UPDATE_CHECK=0",
		} {
			if !slices.Contains(env, wantEnv) {
				t.Fatalf("darwin env %v missing %q", env, wantEnv)
			}
		}
	})
}

func TestFilterCuaCatalogRejectsPackedOnlySurface(t *testing.T) {
	t.Parallel()

	packed := []tool{
		{Name: "apps", Description: "packed apps", InputSchema: json.RawMessage(`{"type":"object","properties":{}}`)},
		{Name: "computer", Description: "packed computer", InputSchema: json.RawMessage(`{"type":"object","properties":{}}`)},
	}
	for _, goos := range []string{"windows", "darwin"} {
		tools, err := filterCuaCatalog(packed, goos)
		if err == nil {
			t.Fatalf("goos=%s: expected error for packed-only catalog, got %d tools", goos, len(tools))
		}
		if !strings.Contains(err.Error(), "--legacy-mcp") {
			t.Fatalf("goos=%s: error %q should mention --legacy-mcp", goos, err.Error())
		}
	}
}

func TestFilterCuaCatalogWindowsLegacyTools(t *testing.T) {
	t.Parallel()

	rawSchema := json.RawMessage(`{"type":"object","properties":{"session":{"type":"string"},"pid":{"type":"number"}},"required":["session","pid"]}`)
	legacy := []tool{
		{Name: "list_windows", Description: "list", InputSchema: rawSchema},
		{Name: "get_window_state", Description: "state", InputSchema: rawSchema},
		{Name: "launch_app", Description: "launch", InputSchema: rawSchema},
		{Name: "click", Description: "click", InputSchema: rawSchema},
		{Name: "type_text", Description: "type", InputSchema: rawSchema},
		{Name: "invoke_menu", Description: "mac only", InputSchema: rawSchema},
	}

	got, err := filterCuaCatalog(legacy, "windows")
	if err != nil {
		t.Fatalf("filterCuaCatalog: %v", err)
	}
	names := make(map[string]tool, len(got))
	for _, item := range got {
		names[item.Name] = item
	}
	for _, want := range []string{"list_windows", "get_window_state", "launch_app", "click", "type_text", "run_actions", "report_blocker", "open_url", checkPermissionsTool} {
		if _, ok := names[want]; !ok {
			t.Fatalf("filtered windows catalog missing %q", want)
		}
	}
	if _, ok := names["invoke_menu"]; ok {
		t.Fatal("filtered windows catalog must exclude mac-only invoke_menu")
	}

	var listSchema map[string]any
	if err := json.Unmarshal(names["list_windows"].InputSchema, &listSchema); err != nil {
		t.Fatalf("unmarshal list_windows schema: %v", err)
	}
	props, _ := listSchema["properties"].(map[string]any)
	if _, hasSession := props["session"]; hasSession {
		t.Fatal("session property should be stripped from list_windows schema")
	}
	var launchSchema map[string]any
	if err := json.Unmarshal(names["launch_app"].InputSchema, &launchSchema); err != nil {
		t.Fatalf("unmarshal launch_app schema: %v", err)
	}
	launchProps, _ := launchSchema["properties"].(map[string]any)
	if _, hasAgentBrowser := launchProps["agent_browser"]; !hasAgentBrowser {
		t.Fatal("windows launch_app schema missing agent_browser property")
	}
}

func buildFakeCuaMCPBinary(t *testing.T, forcePacked bool) string {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	bin := filepath.Join(dir, "fake-cua-driver")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	packedLiteral := "false"
	if forcePacked {
		packedLiteral = "true"
	}
	code := `package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"slices"
)

type req struct {
	ID     any    ` + "`json:\"id\"`" + `
	Method string ` + "`json:\"method\"`" + `
}

func main() {
	hasDirect := slices.Contains(os.Args[1:], "--direct")
	hasLegacy := slices.Contains(os.Args[1:], "--legacy-mcp")
	forcePacked := ` + packedLiteral + `

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	enc := json.NewEncoder(os.Stdout)
	for scanner.Scan() {
		var r req
		if err := json.Unmarshal(scanner.Bytes(), &r); err != nil {
			continue
		}
		if r.ID == nil {
			continue
		}
		switch r.Method {
		case "initialize":
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      r.ID,
				"result": map[string]any{
					"protocolVersion": "2024-11-05",
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]any{"name": "fake-cua", "version": "0.84.1"},
				},
			})
		case "tools/list":
			var tools []map[string]any
			if hasDirect && hasLegacy && !forcePacked {
				schema := map[string]any{"type": "object", "properties": map[string]any{"session": map[string]any{"type": "string"}}}
				for _, name := range []string{"list_windows", "get_window_state", "launch_app", "click", "type_text"} {
					tools = append(tools, map[string]any{"name": name, "description": name, "inputSchema": schema})
				}
			} else {
				schema := map[string]any{"type": "object", "properties": map[string]any{}}
				tools = []map[string]any{
					{"name": "apps", "description": "packed apps", "inputSchema": schema},
					{"name": "computer", "description": "packed computer", "inputSchema": schema},
				}
			}
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      r.ID,
				"result":  map[string]any{"tools": tools},
			})
		default:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      r.ID,
				"error":   map[string]any{"code": -32601, "message": fmt.Sprintf("unsupported %s", r.Method)},
			})
		}
	}
}
`
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module fakecua\n\ngo 1.21\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, []byte(code), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("go", "build", "-o", bin, ".")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake cua binary: %v\n%s", err, out)
	}
	return bin
}

func TestOpenCuaWithCatalogWindowsSubprocess(t *testing.T) {
	if runtime.GOOS == "windows" {
		if err := interactiveSession(); err != nil {
			t.Skipf("non-interactive Windows runner session: %v", err)
		}
	}
	legacyBin := buildFakeCuaMCPBinary(t, false)
	packedBin := buildFakeCuaMCPBinary(t, true)

	t.Run("passes --legacy-mcp and discovers Windows desktop tools", func(t *testing.T) {
		m, err := New(Options{StateDirectory: t.TempDir(), CuaPath: legacyBin})
		if err != nil {
			t.Fatal(err)
		}
		m.goos = "windows"
		op := &operation{manager: m, directory: t.TempDir(), cancel: func() {}}

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		session, tools, err := m.openCuaWithCatalog(ctx, op, true)
		if session != nil {
			defer func() { _ = session.client.close() }()
		}
		if err != nil {
			t.Fatalf("openCuaWithCatalog: %v", err)
		}
		names := make(map[string]bool, len(tools))
		for _, item := range tools {
			names[item.Name] = true
		}
		for _, want := range []string{"list_windows", "get_window_state", "launch_app", "click", "type_text", "run_actions", "report_blocker", "open_url", checkPermissionsTool} {
			if !names[want] {
				t.Fatalf("discovered Windows tools missing %q (got %v)", want, names)
			}
		}
	})

	t.Run("fails loudly when driver returns only packed surface", func(t *testing.T) {
		m, err := New(Options{
			StateDirectory: t.TempDir(),
			CuaPath:        packedBin,
		})
		if err != nil {
			t.Fatal(err)
		}
		m.goos = "windows"
		op := &operation{manager: m, directory: t.TempDir(), cancel: func() {}}

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		session, tools, err := m.openCuaWithCatalog(ctx, op, true)
		if session != nil {
			defer func() { _ = session.client.close() }()
		}
		if err == nil {
			t.Fatalf("expected error on packed-only surface, got %d tools", len(tools))
		}
		if !strings.Contains(err.Error(), "--legacy-mcp") {
			t.Fatalf("error = %q, want mention of --legacy-mcp", err.Error())
		}
	})
}
