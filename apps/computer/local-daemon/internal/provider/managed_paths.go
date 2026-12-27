package provider

import (
	"cmp"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/platform/privatefs"
)

// HarnessRoot returns the shared runtime/harness directory sibling to a
// localmodels StateDirectory, or an empty string when stateDir is unset.
func HarnessRoot(stateDir string) string {
	if stateDir == "" {
		return ""
	}
	return filepath.Clean(filepath.Join(stateDir, "..", "..", "harness"))
}

// RuntimePathLayers keeps explicit overrides separate from managed candidates.
type RuntimePathLayers struct {
	Configured map[string]string
	Managed    map[string]string
}

// ResolveRuntimePaths keeps user overrides explicit. Discovery ranks managed
// subscriptions alongside PATH candidates by version. Managed Pi must be newer
// than bundled Pi, whose entries stay in the bundled layer.
func ResolveRuntimePaths(configured, saved map[string]string, stateDir, bundledPiVersion string, bundledPiPaths ...string) RuntimePathLayers {
	configuredOut := maps.Clone(configured)
	if configuredOut == nil {
		configuredOut = make(map[string]string)
	}
	managedOut := make(map[string]string)
	harness := HarnessRoot(stateDir)
	var bundledPiRoot string
	if stateDir != "" && filepath.IsAbs(stateDir) {
		bundledPiRoot = filepath.Join(filepath.Dir(filepath.Dir(filepath.Clean(stateDir))), "bundled-pi")
	}
	bundledPiValid := bundledPiVersion != "" && parseVersionName(bundledPiVersion).isVersion
	isBundledPiPath := func(exe string) bool {
		if !bundledPiValid || exe == "" {
			return false
		}
		if bundledPiRoot != "" && privatefs.Within(bundledPiRoot, exe) {
			return true
		}
		for _, candidate := range bundledPiPaths {
			if candidate != "" && privatefs.Within(candidate, exe) {
				return true
			}
		}
		return false
	}

	for _, rt := range AllRuntimeTypes() {
		exe := configuredOut[rt]
		if exe == "" {
			continue
		}
		if harness != "" && privatefs.Within(harness, exe) {
			delete(configuredOut, rt)
			if rt == "pi" && isSupersededHarnessPiPath(exe, harness, bundledPiVersion) {
				continue
			}
			if isExecutableFile(exe) {
				managedOut[rt] = exe
			}
		} else if rt == "pi" && isBundledPiPath(exe) {
			delete(configuredOut, rt)
		}
	}

	for rt, exe := range saved {
		if rt == "pi" {
			if harness != "" && privatefs.Within(harness, exe) {
				if !isSupersededHarnessPiPath(exe, harness, bundledPiVersion) && !isExecutableFile(managedOut["pi"]) && isExecutableFile(exe) {
					managedOut["pi"] = exe
				}
			}
			continue
		}
		if harness != "" && privatefs.Within(harness, exe) {
			if !isExecutableFile(managedOut[rt]) && isExecutableFile(exe) {
				managedOut[rt] = exe
			}
			continue
		}
		if !isExecutableFile(configuredOut[rt]) && isExecutableFile(exe) {
			configuredOut[rt] = exe
		}
	}

	if harness != "" {
		// Always prefer the active/newest discovered harness binary over any
		// stale harness-owned path previously recorded in computer.json or
		// model-source.json so in-place managed upgrades take effect even when
		// older version directories remain executable on disk.
		for rt, exe := range discoverHarnessRuntimePaths(harness, bundledPiVersion) {
			managedOut[rt] = exe
		}
	}

	return RuntimePathLayers{Configured: configuredOut, Managed: managedOut}
}

// ResolveHarnessPaths scans harnessRoot for installed managed Runtimes
// (claude, codex, pi, antigravity) and returns any executable found per
// Runtime, filtering out harness-managed Pi versions that are not strictly
// newer than bundledPiVersion.
func ResolveHarnessPaths(harnessRoot, bundledPiVersion string) map[string]string {
	if strings.TrimSpace(harnessRoot) == "" {
		return nil
	}
	return discoverHarnessRuntimePaths(filepath.Clean(harnessRoot), bundledPiVersion)
}

func isSupersededHarnessPiPath(exe, harness, bundledPiVersion string) bool {
	if exe == "" || harness == "" || bundledPiVersion == "" || !parseVersionName(bundledPiVersion).isVersion {
		return false
	}
	if !privatefs.Within(harness, exe) {
		return false
	}
	toolsPiDir := filepath.Join(harness, "tools", "pi")
	if !privatefs.Within(toolsPiDir, exe) {
		return true
	}
	rel, err := filepath.Rel(toolsPiDir, filepath.Clean(exe))
	if err != nil {
		return true
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) < 2 {
		return true
	}
	version := parts[0]
	return !parseVersionName(version).isVersion || compareVersionNames(version, bundledPiVersion) <= 0
}

func isExecutableFile(candidate string) bool {
	if candidate == "" || !filepath.IsAbs(candidate) {
		return false
	}
	info, err := os.Stat(candidate)
	if err != nil {
		return false
	}
	return executableMode(info.Mode())
}

func harnessExecutableInDir(dir string, rt runtimeDefinition) string {
	names := executableNames(rt.Command)
	if rt.Command != rt.Type {
		// Older bundles may use the product name instead of the command.
		names = append(names, executableNames(rt.Type)...)
	}
	for _, name := range names {
		candidate := filepath.Join(dir, name)
		if isExecutableFile(candidate) {
			return candidate
		}
	}
	return ""
}

func harnessVersionExecutable(versionDir string, rt runtimeDefinition) string {
	if exe := harnessExecutableInDir(versionDir, rt); exe != "" {
		return exe
	}
	if exe := harnessExecutableInDir(filepath.Join(versionDir, "bin"), rt); exe != "" {
		return exe
	}
	if rt.Type == "codex" {
		// The managed installer unpacks @openai/codex platform tarballs under
		// package/vendor/<target-triple>/bin/codex(.exe).
		vendorDir := filepath.Join(versionDir, "package", "vendor")
		entries, err := os.ReadDir(vendorDir)
		if err == nil {
			for _, entry := range entries {
				if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
					continue
				}
				if exe := harnessExecutableInDir(filepath.Join(vendorDir, entry.Name(), "bin"), rt); exe != "" {
					return exe
				}
			}
		}
	}
	return ""
}

func harnessToolsExecutable(harness string, rt runtimeDefinition) (string, string) {
	toolsRTDir := filepath.Join(harness, "tools", rt.Type)
	entries, err := os.ReadDir(toolsRTDir)
	if err != nil {
		return "", ""
	}
	bestVersion := ""
	bestExecutable := ""
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		versionDir := filepath.Join(toolsRTDir, name)
		info, err := os.Stat(versionDir)
		if err != nil || !info.IsDir() {
			continue
		}
		candidate := harnessVersionExecutable(versionDir, rt)
		if candidate == "" {
			continue
		}
		if bestExecutable == "" || compareVersionNames(name, bestVersion) > 0 {
			bestVersion = name
			bestExecutable = candidate
		}
	}
	return bestVersion, bestExecutable
}

func discoverHarnessRuntimePaths(harness, bundledPiVersion string) map[string]string {
	paths := make(map[string]string)
	if harness == "" {
		return paths
	}
	bundledPiValid := bundledPiVersion != "" && parseVersionName(bundledPiVersion).isVersion
	binDir := filepath.Join(harness, "bin")
	for _, rt := range runtimeDefinitions {
		if rt.Type == "pi" && bundledPiValid {
			if bestVer, exe := harnessToolsExecutable(harness, rt); exe != "" &&
				parseVersionName(bestVer).isVersion && compareVersionNames(bestVer, bundledPiVersion) > 0 {
				paths[rt.Type] = exe
			}
			continue
		}
		if exe := harnessExecutableInDir(binDir, rt); exe != "" {
			paths[rt.Type] = exe
			continue
		}
		if _, exe := harnessToolsExecutable(harness, rt); exe != "" {
			paths[rt.Type] = exe
		}
	}
	return paths
}

func isASCIIAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func trimLeadingZeros(s string) string {
	trimmed := strings.TrimLeft(s, "0")
	if trimmed == "" {
		return "0"
	}
	return trimmed
}

func compareNumericTokens(a, b string) int {
	a, b = trimLeadingZeros(a), trimLeadingZeros(b)
	if len(a) != len(b) {
		return cmp.Compare(len(a), len(b))
	}
	return strings.Compare(a, b)
}

type parsedVersion struct {
	isVersion bool
	core      []string
	hasPre    bool
	pre       []string
}

func parseVersionName(raw string) parsedVersion {
	s := raw
	if idx := strings.IndexByte(s, '+'); idx >= 0 {
		s = s[:idx]
	}
	if len(s) >= 2 && (s[0] == 'v' || s[0] == 'V') && s[1] >= '0' && s[1] <= '9' {
		s = s[1:]
	}
	coreStr, preStr, hasPre := strings.Cut(s, "-")
	if hasPre && preStr == "" {
		return parsedVersion{}
	}
	parts := strings.Split(coreStr, ".")
	if len(parts) == 0 {
		return parsedVersion{}
	}
	for _, part := range parts {
		if !isASCIIAllDigits(part) {
			return parsedVersion{}
		}
	}
	var pre []string
	if hasPre {
		pre = strings.Split(preStr, ".")
	}
	return parsedVersion{isVersion: true, core: parts, hasPre: hasPre, pre: pre}
}

func splitNaturalChunks(s string) []string {
	var chunks []string
	for i := 0; i < len(s); {
		digit := s[i] >= '0' && s[i] <= '9'
		j := i + 1
		for j < len(s) && (s[j] >= '0' && s[j] <= '9') == digit {
			j++
		}
		chunks = append(chunks, s[i:j])
		i = j
	}
	return chunks
}

func compareNaturalNames(a, b string) int {
	ca, cb := splitNaturalChunks(a), splitNaturalChunks(b)
	for i := range min(len(ca), len(cb)) {
		da, db := isASCIIAllDigits(ca[i]), isASCIIAllDigits(cb[i])
		var c int
		if da && db {
			c = compareNumericTokens(ca[i], cb[i])
		} else {
			c = strings.Compare(ca[i], cb[i])
		}
		if c != 0 {
			return c
		}
	}
	if len(ca) != len(cb) {
		return cmp.Compare(len(ca), len(cb))
	}
	return strings.Compare(a, b)
}

func compareVersionNames(a, b string) int {
	va, vb := parseVersionName(a), parseVersionName(b)
	if va.isVersion != vb.isVersion {
		if va.isVersion {
			return 1
		}
		return -1
	}
	if !va.isVersion {
		return compareNaturalNames(a, b)
	}
	for i := range max(len(va.core), len(vb.core)) {
		segA, segB := "0", "0"
		if i < len(va.core) {
			segA = va.core[i]
		}
		if i < len(vb.core) {
			segB = vb.core[i]
		}
		if c := compareNumericTokens(segA, segB); c != 0 {
			return c
		}
	}
	if va.hasPre != vb.hasPre {
		if !va.hasPre {
			return 1
		}
		return -1
	}
	if va.hasPre {
		for i := range min(len(va.pre), len(vb.pre)) {
			pa, pb := va.pre[i], vb.pre[i]
			da, db := isASCIIAllDigits(pa), isASCIIAllDigits(pb)
			var c int
			switch {
			case da && db:
				c = compareNumericTokens(pa, pb)
			case da != db:
				if da {
					c = -1
				} else {
					c = 1
				}
			default:
				c = strings.Compare(pa, pb)
			}
			if c != 0 {
				return c
			}
		}
		if len(va.pre) != len(vb.pre) {
			return cmp.Compare(len(va.pre), len(vb.pre))
		}
	}
	if len(va.core) != len(vb.core) {
		return cmp.Compare(len(va.core), len(vb.core))
	}
	return strings.Compare(a, b)
}

// ExecutableRuntimePaths filters saved hints when reconciling older installations.
func ExecutableRuntimePaths(saved map[string]string) map[string]string {
	live := maps.Clone(saved)
	maps.DeleteFunc(live, func(_ string, exe string) bool { return !isExecutableFile(exe) })
	return live
}

// PersistedRuntimePaths keeps only executable user overrides. Managed paths must follow upgrades.
func PersistedRuntimePaths(stateDir string, previous, incoming map[string]string) map[string]string {
	harnessRoot := HarnessRoot(stateDir)
	shouldPersist := func(rt, raw string) string {
		if rt == "pi" {
			// Pi is always discovered from Linger's bundled or harness .runtime
			// paths; never persist external Pi paths into model-source.json.
			return ""
		}
		trimmed := strings.TrimSpace(raw)
		if !isExecutableFile(trimmed) {
			return ""
		}
		cleaned := filepath.Clean(trimmed)
		if harnessRoot != "" && privatefs.Within(harnessRoot, cleaned) {
			return ""
		}
		return cleaned
	}

	merged := make(map[string]string, len(runtimeDefinitions))
	for _, rt := range AllRuntimeTypes() {
		if rawIncoming, present := incoming[rt]; present && isExecutableFile(strings.TrimSpace(rawIncoming)) {
			if chosen := shouldPersist(rt, rawIncoming); chosen != "" {
				merged[rt] = chosen
			}
			continue
		}
		if chosen := shouldPersist(rt, previous[rt]); chosen != "" {
			merged[rt] = chosen
		}
	}
	if len(merged) == 0 {
		return nil
	}
	return merged
}
