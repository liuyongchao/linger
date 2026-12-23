package native

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// ccdtShellVariables are the TeamHub CLI settings a Run's shell needs; the
// credential stays in the private profile file TEAMHUB_CONFIG names.
var ccdtShellVariables = []string{"TEAMHUB_CONFIG", "TEAMHUB_PROFILE", "LINGER_WEB_ACCESS_CONFIG", "LINGER_CLI_NODE_PATH"}

// ccdtShellBridge gives a CCDT turn its TeamHub CLI. Claude Code runs on the
// CC Desk Tunnel service and runs commands on this Computer through ccdt's
// SSH channel, in a new shell without the Run's environment, so `teamhub`
// is missing there. It writes wrappers under root that set this Run's TeamHub
// settings and run the bundled CLI, and returns the note the turn's prompt
// carries. Without a TeamHub CLI in the Run it writes nothing and returns "".
func ccdtShellBridge(root string, env map[string]string) (string, error) {
	values := map[string]string{}
	for key, value := range env {
		values[strings.ToUpper(key)] = value
	}
	config := values["TEAMHUB_CONFIG"]
	executable := findTeamHubCLI(values["PATH"])
	if config == "" || executable == "" {
		return "", nil
	}
	sum := sha256.Sum256([]byte(config))
	dir := filepath.Join(root, hex.EncodeToString(sum[:8]))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	var sh strings.Builder
	sh.WriteString("#!/bin/sh\n# This Agent's Linger TeamHub CLI, for commands CCDT runs on this Computer.\n")
	for _, name := range ccdtShellVariables {
		if value := values[name]; value != "" {
			fmt.Fprintf(&sh, "export %s=%s\n", name, shellQuote(value))
		}
	}
	fmt.Fprintf(&sh, "exec %s \"$@\"\n", shellQuote(filepath.ToSlash(executable)))
	shPath := filepath.Join(dir, "teamhub")
	if err := os.WriteFile(shPath, []byte(sh.String()), 0o700); err != nil {
		return "", err
	}
	if runtime.GOOS != "windows" {
		return "<linger-computer>\nYour commands run on this Linger Computer in a new shell without Linger's environment, so `teamhub` is not on its PATH. Wherever your instructions run `teamhub`, run " +
			shellQuote(shPath) + " with the same arguments instead; it is the same TeamHub CLI with this Agent's profile.\n</linger-computer>", nil
	}
	var ps strings.Builder
	ps.WriteString("# This Agent's Linger TeamHub CLI, for commands CCDT runs on this Computer.\n")
	for _, name := range ccdtShellVariables {
		if value := values[name]; value != "" {
			fmt.Fprintf(&ps, "$env:%s = %s\n", name, powerShellQuote(value))
		}
	}
	fmt.Fprintf(&ps, "$env:PATH = %s + [IO.Path]::PathSeparator + $env:PATH\n", powerShellQuote(filepath.Dir(executable)))
	fmt.Fprintf(&ps, "& %s @args\nexit $LASTEXITCODE\n", powerShellQuote(executable))
	psPath := filepath.Join(dir, "teamhub.ps1")
	// PowerShell reads a script without a byte order mark as the system code
	// page; the BOM keeps non-ASCII paths intact.
	if err := os.WriteFile(psPath, append([]byte("\ufeff"), ps.String()...), 0o600); err != nil {
		return "", err
	}
	return "<linger-computer>\nYour commands run on this Linger Computer in a new shell without Linger's environment, so `teamhub` is not on its PATH. Wherever your instructions run `teamhub`, run this Agent's TeamHub CLI with the same arguments instead:\n" +
		"- PowerShell: & " + powerShellQuote(psPath) + " <arguments>\n" +
		"- Bash: " + shellQuote(filepath.ToSlash(shPath)) + " <arguments>\n</linger-computer>", nil
}

// findTeamHubCLI returns the TeamHub CLI on the Run's PATH, the one Linger
// puts first.
func findTeamHubCLI(path string) string {
	names := []string{"teamhub"}
	if runtime.GOOS == "windows" {
		names = []string{"teamhub.exe", "teamhub.cmd"}
	}
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			continue
		}
		for _, name := range names {
			candidate := filepath.Join(dir, name)
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
				return candidate
			}
		}
	}
	return ""
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func powerShellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}
