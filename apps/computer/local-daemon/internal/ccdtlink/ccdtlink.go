// Package ccdtlink keeps this Computer's connection to a CC Desk Tunnel
// service: where the bundled ccdt lives, the private ccdt configuration
// directory Linger signs in to, and the last connection check with the
// models the service offered.
package ccdtlink

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/process"
	wire "github.com/simplexai-labs/linger/contracts-go/runnergateway"
)

// Environment overrides for development: the ccdt.mjs to run and the Node
// that runs it.
const (
	ScriptEnv = "LINGER_CCDT_SCRIPT"
	NodeEnv   = "LINGER_CCDT_NODE"
)

// Error codes the Agent Service and the web app know.
const (
	CodeNotBundled       = "CCDT_NOT_BUNDLED"
	CodeNotConfigured    = "CCDT_NOT_CONFIGURED"
	CodeLoginFailed      = "CCDT_LOGIN_FAILED"
	CodeConnectionFailed = "CCDT_CONNECTION_FAILED"
)

// Install is the ccdt a Computer runs: Node with ccdt.mjs as its first
// argument. PowerShell is set on Windows when ccdt comes without its own
// PowerShell 7 and runs Linger's (runtime/pwsh) instead.
type Install struct {
	Node, Script, PowerShell string
}

// Leading is the argv prefix ahead of a ccdt subcommand.
func (i Install) Leading() []string { return []string{i.Script} }

func nodeName() string {
	if runtime.GOOS == "windows" {
		return "node.exe"
	}
	return "node"
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// Locate finds the ccdt bundled with this Computer: <root>/ccdt/ccdt.mjs run
// by <root>/runtime/bin/node, where <root> holds the daemon's directory.
// LINGER_CCDT_SCRIPT and LINGER_CCDT_NODE override either for development.
func Locate(env map[string]string) (Install, error) {
	lookup := func(key string) string {
		if value := strings.TrimSpace(env[key]); value != "" {
			return value
		}
		return strings.TrimSpace(os.Getenv(key))
	}
	var roots []string
	if executable, err := os.Executable(); err == nil {
		if resolved, err := filepath.EvalSymlinks(executable); err == nil {
			executable = resolved
		}
		roots = append(roots, filepath.Dir(filepath.Dir(executable)), filepath.Dir(executable))
	}
	script := lookup(ScriptEnv)
	if script == "" {
		for _, root := range roots {
			if candidate := filepath.Join(root, "ccdt", "ccdt.mjs"); isFile(candidate) {
				script = candidate
				break
			}
		}
	}
	if script == "" || !isFile(script) {
		return Install{}, errors.New("ccdt is not bundled with this Computer")
	}
	node := lookup(NodeEnv)
	if node == "" {
		candidates := []string{}
		for _, root := range roots {
			candidates = append(candidates, filepath.Join(root, "runtime", "bin", nodeName()))
		}
		candidates = append(candidates, filepath.Join(filepath.Dir(script), nodeName()))
		for _, candidate := range candidates {
			if isFile(candidate) {
				node = candidate
				break
			}
		}
	}
	if node == "" {
		found, err := exec.LookPath("node")
		if err != nil {
			return Install{}, errors.New("no Node runtime for ccdt")
		}
		node = found
	}
	install := Install{Node: node, Script: script}
	// The Windows desktop app brings PowerShell 7 once, in runtime/pwsh, so
	// its ccdt leaves out vendor/pwsh; the Computer release keeps ccdt's own.
	if runtime.GOOS == "windows" && !isFile(filepath.Join(filepath.Dir(script), "vendor", "pwsh", "pwsh.exe")) {
		for _, root := range roots {
			if candidate := filepath.Join(root, "runtime", "pwsh", "pwsh.exe"); isFile(candidate) {
				install.PowerShell = candidate
				break
			}
		}
	}
	return install, nil
}

// Status is the remembered connection: never the credential itself, which
// only ccdt's own configuration directory keeps.
type Status struct {
	Revision    uint64                 `json:"revision,omitempty"`
	ServerURL   string                 `json:"server_url,omitempty"`
	Fingerprint string                 `json:"fingerprint,omitempty"`
	State       string                 `json:"state,omitempty"`
	CheckedAt   time.Time              `json:"checked_at"`
	Version     string                 `json:"version,omitempty"`
	Models      []wire.RuntimeModel    `json:"models"`
	Error       *wire.AgentRunnerError `json:"error,omitempty"`
}

// Configured reports whether ccdt is signed in to a service.
func (s Status) Configured() bool { return s.ServerURL != "" && s.State != "cleared" }

// Wire renders the status for the Agent Service.
func (s Status) Wire() wire.CcdtStatus {
	state := s.State
	if state == "" {
		state = "cleared"
	}
	checked := s.CheckedAt
	if checked.IsZero() {
		checked = time.Now().UTC()
	}
	models := s.Models
	if models == nil {
		models = []wire.RuntimeModel{}
	}
	return wire.CcdtStatus{State: state, CheckedAt: checked.UTC().Format(time.RFC3339Nano), Version: s.Version, Models: models, Error: s.Error}
}

// ProbeFunc opens one ccdt ACP session in dir and returns the models the
// service offers with the thinking levels each accepts.
type ProbeFunc func(ctx context.Context, install Install, env map[string]string, dir string) ([]wire.RuntimeModel, error)

// Manager owns the ccdt configuration directory under the daemon's state.
type Manager struct {
	root  string
	probe ProbeFunc
	mu    sync.Mutex
	state Status
}

var (
	defaultMu      sync.RWMutex
	defaultManager *Manager
)

// SetDefault installs the Manager Runtime discovery and execution use.
func SetDefault(m *Manager) {
	defaultMu.Lock()
	defaultManager = m
	defaultMu.Unlock()
}

// Default returns the installed Manager, or nil.
func Default() *Manager {
	defaultMu.RLock()
	defer defaultMu.RUnlock()
	return defaultManager
}

// Open loads the remembered status from <stateDir>/ccdt.
func Open(stateDir string, probe ProbeFunc) (*Manager, error) {
	m := &Manager{root: filepath.Join(stateDir, "ccdt"), probe: probe}
	if err := os.MkdirAll(m.ConfigDir(), 0o700); err != nil {
		return nil, err
	}
	if data, err := os.ReadFile(m.statusPath()); err == nil {
		_ = json.Unmarshal(data, &m.state)
	}
	return m, nil
}

// ConfigDir is the CCDT_CONFIG_DIR every ccdt Linger starts uses, apart from
// the person's own ccdt and CC Desk Tunnel client.
func (m *Manager) ConfigDir() string { return filepath.Join(m.root, "config") }

// ShellDir holds the TeamHub CLI wrappers CCDT turns run on this Computer.
func (m *Manager) ShellDir() string { return filepath.Join(m.root, "shell") }

func (m *Manager) statusPath() string { return filepath.Join(m.root, "status.json") }

// Env adds what a ccdt process needs to env.
func (m *Manager) Env(env map[string]string) map[string]string {
	out := make(map[string]string, len(env)+1)
	for key, value := range env {
		out[key] = value
	}
	out["CCDT_CONFIG_DIR"] = m.ConfigDir()
	dropCredentialedProxies(out)
	if install, err := Locate(env); err == nil && install.PowerShell != "" && strings.TrimSpace(out["CCDT_POWERSHELL"]) == "" {
		out["CCDT_POWERSHELL"] = install.PowerShell
	}
	delete(out, "CCDT_TOKEN")
	delete(out, "CC_DESK_TUNNEL_SERVICE")
	return out
}

// dropCredentialedProxies removes proxy settings that carry a user name or
// password. ccdt keeps only the host and port of a proxy and never sends
// Proxy-Authorization, so the Desktop runtime relay, which requires it, answers
// every CONNECT with 407 and ccdt reports that the system proxy refused the
// connection. Without such a proxy ccdt reaches its service directly.
func dropCredentialedProxies(env map[string]string) {
	for key, value := range env {
		switch strings.ToUpper(key) {
		case "HTTPS_PROXY", "HTTP_PROXY", "ALL_PROXY":
			if parsed, err := url.Parse(value); err == nil && parsed.User != nil {
				delete(env, key)
			}
		}
	}
}

// Snapshot returns the remembered status.
func (m *Manager) Snapshot() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state
}

func (m *Manager) save(status Status) {
	m.state = status
	if data, err := json.MarshalIndent(status, "", "  "); err == nil {
		_ = os.WriteFile(m.statusPath(), data, 0o600)
	}
}

func failure(code, message string, retryable bool) *wire.AgentRunnerError {
	return &wire.AgentRunnerError{Code: code, Message: message, Retryable: retryable}
}

// shorten keeps a ccdt message readable and bounded.
func shorten(text string) string {
	text = strings.TrimSpace(strings.ReplaceAll(text, "\r", ""))
	lines := strings.Split(text, "\n")
	kept := []string{}
	for _, line := range lines {
		if line = strings.TrimSpace(line); line != "" {
			kept = append(kept, line)
		}
	}
	text = strings.Join(kept, "；")
	if runes := []rune(text); len(runes) > 400 {
		text = string(runes[:400]) + "…"
	}
	return text
}

func (m *Manager) run(ctx context.Context, install Install, env map[string]string, stdin string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, install.Node, append(install.Leading(), args...)...)
	cmd.Dir = m.root
	if len(env) == 0 {
		env = map[string]string{}
		for _, entry := range os.Environ() {
			if key, value, ok := strings.Cut(entry, "="); ok && key != "" {
				env[key] = value
			}
		}
	}
	merged := m.Env(env)
	cmd.Env = make([]string, 0, len(merged))
	for key, value := range merged {
		cmd.Env = append(cmd.Env, key+"="+value)
	}
	cmd.Stdin = strings.NewReader(stdin)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	process.HideWindow(cmd)
	err := cmd.Run()
	return output.String(), err
}

// Version runs `ccdt --version`.
func (m *Manager) Version(ctx context.Context, install Install, env map[string]string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	output, err := m.run(ctx, install, env, "", "--version")
	if err != nil {
		return "", fmt.Errorf("ccdt --version: %s", shorten(output))
	}
	version := strings.TrimSpace(output)
	version = strings.TrimSpace(strings.TrimPrefix(version, "ccdt"))
	if fields := strings.Fields(version); len(fields) > 0 {
		version = fields[0]
	}
	return version, nil
}

// Configure signs ccdt in to the service and checks the connection. A
// connection already checked at the same revision is kept as it is.
func (m *Manager) Configure(ctx context.Context, env map[string]string, connection wire.CcdtConnection) Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	current := m.state
	if current.Configured() && current.Revision == connection.Revision && current.State == "ready" &&
		current.ServerURL == connection.ServerURL && current.Fingerprint == connection.Fingerprint {
		return current
	}
	status := Status{Revision: connection.Revision, ServerURL: connection.ServerURL, Fingerprint: connection.Fingerprint, State: "failed", CheckedAt: time.Now().UTC(), Models: []wire.RuntimeModel{}}
	install, err := Locate(env)
	if err != nil {
		status.Error = failure(CodeNotBundled, "This Computer has no bundled ccdt", false)
		m.save(status)
		return status
	}
	if err := os.RemoveAll(m.ConfigDir()); err != nil {
		status.Error = failure(CodeLoginFailed, "Could not reset the ccdt configuration: "+err.Error(), true)
		m.save(status)
		return status
	}
	_ = os.MkdirAll(m.ConfigDir(), 0o700)
	loginCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	output, err := m.run(loginCtx, install, env, connection.Token+"\n", "login", connection.ServerURL, "--fingerprint", connection.Fingerprint, "--token-stdin")
	cancel()
	if err != nil {
		message := shorten(output)
		if message == "" {
			message = err.Error()
		}
		status.Error = failure(CodeLoginFailed, message, true)
		m.save(status)
		return status
	}
	m.save(status)
	return m.checkLocked(ctx, env, install)
}

// Test checks the configured connection again.
func (m *Manager) Test(ctx context.Context, env map[string]string) Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.state.Configured() {
		status := m.state
		status.State, status.CheckedAt = "failed", time.Now().UTC()
		status.Error = failure(CodeNotConfigured, "CCDT is not configured on this Computer", false)
		return status
	}
	install, err := Locate(env)
	if err != nil {
		status := m.state
		status.State, status.CheckedAt = "failed", time.Now().UTC()
		status.Error = failure(CodeNotBundled, "This Computer has no bundled ccdt", false)
		m.save(status)
		return status
	}
	return m.checkLocked(ctx, env, install)
}

func (m *Manager) checkLocked(ctx context.Context, env map[string]string, install Install) Status {
	status := m.state
	status.CheckedAt = time.Now().UTC()
	status.Error = nil
	if version, err := m.Version(ctx, install, env); err == nil {
		status.Version = version
	}
	dir := filepath.Join(m.root, "Linger 连接测试")
	_ = os.MkdirAll(dir, 0o700)
	probeCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	var models []wire.RuntimeModel
	err := errors.New("no probe")
	if m.probe != nil {
		models, err = m.probe(probeCtx, install, m.Env(env), dir)
	}
	if err != nil {
		status.State = "failed"
		status.Error = failure(CodeConnectionFailed, shorten(err.Error()), true)
		m.save(status)
		return status
	}
	status.State, status.Models = "ready", models
	m.save(status)
	return status
}

// Clear signs ccdt out by removing Linger's ccdt configuration.
func (m *Manager) Clear() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	_ = os.RemoveAll(m.ConfigDir())
	_ = os.MkdirAll(m.ConfigDir(), 0o700)
	status := Status{State: "cleared", CheckedAt: time.Now().UTC(), Version: m.state.Version, Models: []wire.RuntimeModel{}}
	m.save(status)
	return status
}
