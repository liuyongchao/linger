package native

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"runtime"
	"slices"
	"sort"
	"strings"

	localworkspace "github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/workspace"
)

const (
	claudeDisableNonessentialTrafficKey = "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC"
	claudeGitBashPathKey                = "CLAUDE_CODE_GIT_BASH_PATH"
	gitConfigNoSystemKey                = "GIT_CONFIG_NOSYSTEM"
	gitConfigSystemKey                  = "GIT_CONFIG_SYSTEM"
)

// ClaudeEnvironment returns a copy of env with
// CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1 set unless the caller already
// configured it, suppressing Claude Code's periodic /api/hello connectivity
// checks against local gateways without mutating env. On Windows, when
// CLAUDE_CODE_GIT_BASH_PATH targets a Git installation whose system
// etc/gitconfig configures helper-selector, it also sets GIT_CONFIG_NOSYSTEM=1
// unless GIT_CONFIG_NOSYSTEM or GIT_CONFIG_SYSTEM is already set.
func ClaudeEnvironment(env map[string]string) map[string]string {
	return claudeEnvironmentForOS(env, runtime.GOOS)
}

func claudeEnvironmentForOS(env map[string]string, goos string) map[string]string {
	cloned := withEnvDefault(env, claudeDisableNonessentialTrafficKey, "1")
	if goos == "windows" &&
		!hasEnvKey(cloned, gitConfigNoSystemKey) &&
		!hasEnvKey(cloned, gitConfigSystemKey) {
		if gitBashPath := lookupEnvKeyFold(cloned, claudeGitBashPathKey); gitBashPath != "" &&
			localworkspace.GitInstallUsesCredentialHelperSelector(gitBashPath) {
			cloned[gitConfigNoSystemKey] = "1"
		}
	}
	return cloned
}

func withEnvDefault(env map[string]string, key, value string) map[string]string {
	cloned := maps.Clone(env)
	if cloned == nil {
		cloned = make(map[string]string, 1)
	}
	if !hasEnvKey(cloned, key) {
		cloned[key] = value
	}
	return cloned
}

func invocationWithEnvDefault(inv Invocation, key, value string) Invocation {
	out := inv
	out.Leading = slices.Clone(inv.Leading)
	var base []string
	if inv.Env == nil {
		base = os.Environ()
	} else {
		base = slices.Clone(inv.Env)
	}
	if !hasEnvEntry(base, key) {
		base = append(base, key+"="+value)
	}
	out.Env = base
	return out
}

// claudeInvocation returns a copy of inv whose child environment applies
// ClaudeEnvironment's defaults without mutating inv.Env.
func claudeInvocation(inv Invocation) Invocation {
	return claudeInvocationForOS(inv, runtime.GOOS)
}

func claudeInvocationForOS(inv Invocation, goos string) Invocation {
	out := invocationWithEnvDefault(inv, claudeDisableNonessentialTrafficKey, "1")
	if goos == "windows" &&
		!hasEnvEntry(out.Env, gitConfigNoSystemKey) &&
		!hasEnvEntry(out.Env, gitConfigSystemKey) {
		if gitBashPath := lookupEnvEntryFold(out.Env, claudeGitBashPathKey); gitBashPath != "" &&
			localworkspace.GitInstallUsesCredentialHelperSelector(gitBashPath) {
			out.Env = append(out.Env, gitConfigNoSystemKey+"=1")
		}
	}
	return out
}

// On Windows, agy's detached updater opens a console when it runs agy --version.
// agy < 1.6.2 (including Linger's pinned 1.5.20) only honors the exact string "true",
// which 1.6.2+ also accepts.
const (
	antigravityDisableAutoUpdateKey   = "AGY_CLI_DISABLE_AUTO_UPDATE"
	antigravityDisableAutoUpdateValue = "true"
)

// AntigravityEnvironment returns a copy of env with
// AGY_CLI_DISABLE_AUTO_UPDATE=true set unless the caller already configured it,
// without mutating env.
func AntigravityEnvironment(env map[string]string) map[string]string {
	return withEnvDefault(env, antigravityDisableAutoUpdateKey, antigravityDisableAutoUpdateValue)
}

// AntigravityInvocation returns a copy of inv whose child environment sets
// AGY_CLI_DISABLE_AUTO_UPDATE=true unless the caller already configured it,
// without mutating inv.Env.
func AntigravityInvocation(inv Invocation) Invocation {
	return invocationWithEnvDefault(inv, antigravityDisableAutoUpdateKey, antigravityDisableAutoUpdateValue)
}

func hasEnvKey(env map[string]string, name string) bool {
	for key := range env {
		if strings.EqualFold(key, name) {
			return true
		}
	}
	return false
}

func lookupEnvKeyFold(env map[string]string, name string) string {
	if value, ok := env[name]; ok {
		return strings.TrimSpace(value)
	}
	var matched []string
	for key := range env {
		if strings.EqualFold(key, name) {
			matched = append(matched, key)
		}
	}
	if len(matched) == 0 {
		return ""
	}
	sort.Strings(matched)
	return strings.TrimSpace(env[matched[0]])
}

func hasEnvEntry(entries []string, name string) bool {
	for _, entry := range entries {
		if key, _, ok := strings.Cut(entry, "="); ok && strings.EqualFold(key, name) {
			return true
		}
	}
	return false
}

func lookupEnvEntryFold(entries []string, name string) string {
	for i := len(entries) - 1; i >= 0; i-- {
		if key, value, ok := strings.Cut(entries[i], "="); ok && key == name {
			return strings.TrimSpace(value)
		}
	}
	for i := len(entries) - 1; i >= 0; i-- {
		if key, value, ok := strings.Cut(entries[i], "="); ok && strings.EqualFold(key, name) {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// Keys a parent Claude Code session sets about itself. A child must not
// inherit them, or it would identify as that session.
var claudeSessionKeys = []string{
	"CLAUDECODE",
	"CLAUDE_CODE_ENTRYPOINT",
	"CLAUDE_CODE_EXECPATH",
	"CLAUDE_CODE_SESSION_ID",
	"CLAUDE_CODE_SSE_PORT",
}

// childEnvironment renders Profile.Env for a provider process. It never
// consults the Daemon's own environment, which carries Daemon secrets.
func childEnvironment(env map[string]string) []string {
	kept := make(map[string]string, len(env))
	for key, value := range env {
		if !claudeSessionKey(key) && !strings.EqualFold(key, piWarmupEnvKey) {
			kept[key] = value
		}
	}
	return renderEnvironment(kept)
}

func claudeSessionKey(key string) bool {
	upper := strings.ToUpper(key)
	if strings.HasPrefix(upper, "CLAUDECODE_") {
		return true
	}
	for _, reserved := range claudeSessionKeys {
		if upper == reserved {
			return true
		}
	}
	return false
}

// profileInvocation is the invocation of a provider process: the profile's
// program, optional wrapper arguments, and the filtered child environment.
func profileInvocation(program string, leading []string, env map[string]string) Invocation {
	invocation := NewInvocation(program, leading)
	invocation.Env = childEnvironment(env)
	return invocation
}

// mcpNamespace is the MCP set an Operation runs with. The Daemon owns the MCP
// namespace of every Operation, so no set means the empty set, never the
// CLI's own servers: a prepare and the Run that adopts it always match.
func mcpNamespace(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return json.RawMessage(`{"mcpServers":{}}`)
	}
	return raw
}
