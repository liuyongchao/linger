package localmodels

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/platform/privatefs"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/redact"
	localworkspace "github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/workspace"
	wire "github.com/simplexai-labs/linger/contracts-go/runnergateway"
)

const (
	modelSourceSchema = "localmodels.model-source/v1"

	// Leave headroom inside the Runner Gateway's 180s apply budget so the
	// Computer returns a structured MODEL_SOURCE_TIMEOUT before the gateway aborts.
	defaultModelSourceTimeout = 165 * time.Second
	// Leave headroom inside the Runner Gateway's 45s status/probe budget so the
	// Computer returns a structured timeout before the gateway aborts.
	defaultModelSourceStatusTimeout = 40 * time.Second
	defaultByokTestTimeout          = 40 * time.Second
	// Reserve 15s inside Apply's 165s budget for synchronous post-apply Runtime
	// discovery while capping discovery at 30s when apply finishes earlier.
	defaultOnAppliedReserve = 15 * time.Second
	defaultOnAppliedMax     = 30 * time.Second
)

// ModelSourceError carries a structured error code and message from model
// source operations without exposing local file paths or credentials.
type ModelSourceError struct {
	Code      string
	Message   string
	Retryable bool
}

func (e *ModelSourceError) Error() string { return e.Message }

// ModelSourceApply describes one model-source switch requested by the Computer owner.
type ModelSourceApply struct {
	Mode         string
	Runtime      string
	LocalModelID string
	RemoteKit    *KitClient
	RemoteAudio  bool
	Byok         *wire.ByokConfigInput
	// RuntimePaths carries optional caller-observed runtime executable paths
	// (e.g. setup descriptors) to merge and persist atomically into
	// model-source.json without a secondary TypeScript writer.
	RuntimePaths map[string]string
}

// OverlayState is the active model-source profile persisted in
// <state_dir>/model-source.json.
type OverlayState struct {
	RemoteAudio  bool
	Mode         string
	Runtime      string
	RuntimeModel string
	// ModelLabel names the model the source serves, as the person entered it.
	ModelLabel   string
	GatewayURL   string
	Environment  map[string]string
	RuntimePaths map[string]string
	// NeedsCleanup is true when the persisted file still carries legacy
	// CODEX_HOME/CLAUDE_CONFIG_DIR overrides, a stale non-pi runtime, a stale
	// local gateway_url, or an older profile directory path.
	NeedsCleanup bool
}

type storedModelSourceFile struct {
	Schema       string            `json:"schema"`
	Mode         string            `json:"mode"`
	Runtime      string            `json:"runtime"`
	RuntimeModel string            `json:"runtime_model"`
	RemoteKit    bool              `json:"remote_kit,omitempty"`
	RemoteAudio  bool              `json:"remote_audio,omitempty"`
	ModelLabel   string            `json:"model_label,omitempty"`
	GatewayURL   *string           `json:"gateway_url"`
	Environment  map[string]string `json:"environment"`
	RuntimePaths map[string]string `json:"runtime_paths,omitempty"`
}

// stripManagedOverlayEnvKeys lists profile environment variables that older
// Bifrost/localmodels releases wrote; OverlayEnvironment always strips stale
// managed paths for all three from base while only ever setting
// PI_CODING_AGENT_DIR.
var stripManagedOverlayEnvKeys = []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "PI_CODING_AGENT_DIR"}

var managedProfileHomes = []string{"pi-home", "byok-home", "gateway-home"}

// isSupportedModelSourceMode reports whether mode is one of the valid modes.
func isSupportedModelSourceMode(mode string) bool {
	return slices.Contains([]string{"local", "subscription", "byok"}, mode)
}

// ReadOverlay reads the persisted model-source.json from stateDir, returning
// nil when absent or invalid so callers preserve existing behavior. Only
// PI_CODING_AGENT_DIR is loaded into Environment; legacy CODEX_HOME and
// CLAUDE_CONFIG_DIR entries are ignored and flagged via NeedsCleanup.
func ReadOverlay(stateDir string) *OverlayState {
	if stateDir == "" {
		return nil
	}
	path := filepath.Join(stateDir, "model-source.json")
	cacheGen := overlayFileCache.snapshotGen()
	info, statErr := os.Lstat(path)
	if statErr != nil {
		overlayFileCache.invalidate(path)
		return nil
	}
	if info.Mode().IsRegular() {
		if cached, ok := overlayFileCache.get(path, info); ok {
			return cloneOverlayState(cached)
		}
	} else {
		overlayFileCache.invalidate(path)
	}
	overlayFileCache.loads.Add(1)
	raw, err := readBounded(path, 64*1024)
	if err != nil {
		overlayFileCache.invalidate(path)
		return nil
	}
	var doc storedModelSourceFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		overlayFileCache.invalidate(path)
		return nil
	}
	if doc.Schema != modelSourceSchema ||
		!isSupportedModelSourceMode(doc.Mode) ||
		!slices.Contains(provider.AllRuntimeTypes(), doc.Runtime) {
		overlayFileCache.invalidate(path)
		return nil
	}
	env := make(map[string]string)
	if value := strings.TrimSpace(doc.Environment["PI_CODING_AGENT_DIR"]); value != "" && filepath.IsAbs(value) {
		env["PI_CODING_AGENT_DIR"] = filepath.Clean(value)
	}
	paths := make(map[string]string)
	for _, rt := range provider.AllRuntimeTypes() {
		if value := strings.TrimSpace(doc.RuntimePaths[rt]); value != "" && filepath.IsAbs(value) {
			paths[rt] = filepath.Clean(value)
		}
	}
	gatewayURL := ""
	if doc.GatewayURL != nil {
		gatewayURL = strings.TrimSpace(*doc.GatewayURL)
	}
	runtimeName := doc.Runtime
	needsCleanup := strings.TrimSpace(doc.Environment["CODEX_HOME"]) != "" ||
		strings.TrimSpace(doc.Environment["CLAUDE_CONFIG_DIR"]) != ""
	if doc.Mode == "subscription" && runtimeName == "pi" {
		// Pi is Linger-managed for local models and BYOK only; migrate legacy
		// subscription+pi state on disk to claude cleanly on upgrade.
		runtimeName = "claude"
		needsCleanup = true
	}
	if doc.Mode == "local" || doc.Mode == "byok" {
		if runtimeName != "pi" || env["PI_CODING_AGENT_DIR"] != ManagedPiDir(stateDir) {
			needsCleanup = true
		}
		if doc.Mode == "local" && gatewayURL != "" {
			needsCleanup = true
		}
	}
	overlay := &OverlayState{
		RemoteAudio:  doc.RemoteAudio && doc.Mode == "local" && IsRemoteKitModel(doc.RuntimeModel),
		Mode:         doc.Mode,
		Runtime:      runtimeName,
		RuntimeModel: strings.TrimSpace(doc.RuntimeModel),
		ModelLabel:   strings.TrimSpace(doc.ModelLabel),
		GatewayURL:   gatewayURL,
		Environment:  env,
		RuntimePaths: paths,
		NeedsCleanup: needsCleanup,
	}
	if info.Mode().IsRegular() {
		if postInfo, postErr := os.Lstat(path); postErr == nil && postInfo.Mode().IsRegular() && sameStatInfo(info, postInfo) {
			overlayFileCache.setIfGen(path, postInfo, cloneOverlayState(overlay), cacheGen)
		}
	}
	return overlay
}

func hasManagedProfileSuffix(cleaned string, homes ...string) bool {
	matchHome := func(part string) bool {
		if runtime.GOOS == "windows" {
			return slices.ContainsFunc(homes, func(home string) bool { return strings.EqualFold(part, home) })
		}
		return slices.Contains(homes, part)
	}
	matchSegment := func(part, want string) bool {
		if runtime.GOOS == "windows" {
			return strings.EqualFold(part, want)
		}
		return part == want
	}
	parts := strings.Split(filepath.ToSlash(cleaned), "/")
	for i := range parts {
		if !matchSegment(parts[i], "localmodels") && !matchSegment(parts[i], "model-source") {
			continue
		}
		if i+1 < len(parts) && matchHome(parts[i+1]) {
			return true
		}
		if i+2 < len(parts) && (matchSegment(parts[i+1], "tools") || matchSegment(parts[i+1], "state")) && matchHome(parts[i+2]) {
			return true
		}
	}
	return false
}

func isManagedProfilePath(stateDir, candidate string, homes ...string) bool {
	if candidate == "" {
		return false
	}
	cleaned := filepath.Clean(candidate)
	if stateDir != "" {
		for _, root := range []string{stateDir, ToolsDirectory(stateDir)} {
			if root == "" {
				continue
			}
			for _, sub := range homes {
				if privatefs.Within(filepath.Join(root, sub), cleaned) {
					return true
				}
			}
		}
	}
	return hasManagedProfileSuffix(cleaned, homes...)
}

func staticManagedPiRoots(stateDir string) []string {
	trimmedState := strings.TrimSpace(stateDir)
	if trimmedState == "" || !filepath.IsAbs(trimmedState) {
		return []string{}
	}
	return normalizeManagedPiRoots(trimmedState, ToolsDirectory(trimmedState))
}

func normalizeManagedPiRoots(dirs ...string) []string {
	roots := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		trimmed := strings.TrimSpace(dir)
		if trimmed == "" || !filepath.IsAbs(trimmed) {
			continue
		}
		cleaned := filepath.Clean(trimmed)
		if !slices.Contains(roots, cleaned) {
			roots = append(roots, cleaned)
		}
	}
	return roots
}

// ManagedPiRoots returns the verified managed root directories whose Pi agent
// profiles belong to stateDir.
func ManagedPiRoots(_ map[string]string, stateDir string) []string {
	return staticManagedPiRoots(stateDir)
}

// ManagedPiRootCache caches verified Linger-managed Pi profile roots so Run
// startup sync reads an in-memory snapshot without scanning legacy gateway files.
type ManagedPiRootCache struct {
	stateDir string
	mu       sync.RWMutex
	roots    []string
}

// NewManagedPiRootCache returns a cache initialized with the deterministic
// managed Pi roots for stateDir.
func NewManagedPiRootCache(stateDir string) *ManagedPiRootCache {
	return &ManagedPiRootCache{
		stateDir: stateDir,
		roots:    staticManagedPiRoots(stateDir),
	}
}

// Refresh recomputes the verified managed Pi roots for stateDir, stores a
// cloned snapshot in the cache, and returns a cloned copy.
func (c *ManagedPiRootCache) Refresh(baseEnv map[string]string) []string {
	if c == nil {
		return nil
	}
	roots := ManagedPiRoots(baseEnv, c.stateDir)
	c.mu.Lock()
	c.roots = slices.Clone(roots)
	c.mu.Unlock()
	return slices.Clone(roots)
}

// Set stores a normalized copy of roots in the cache, falling back to the
// deterministic static roots for stateDir when no valid absolute root is given.
func (c *ManagedPiRootCache) Set(roots []string) {
	if c == nil {
		return
	}
	normalized := normalizeManagedPiRoots(roots...)
	if len(normalized) == 0 {
		normalized = staticManagedPiRoots(c.stateDir)
	}
	c.mu.Lock()
	c.roots = normalized
	c.mu.Unlock()
}

// Roots returns a cloned copy of the cached managed Pi roots without reading
// disk.
func (c *ManagedPiRootCache) Roots() []string {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return slices.Clone(c.roots)
}

// GatewayRuntime reports whether a Runtime with this effective environment
// runs on a Daemon-managed local-model or BYOK profile rather than its vendor
// subscription. Only Pi uses a Daemon-managed profile; external subscription
// Runtimes (Codex, Claude, Antigravity) always use their native home directories.
func GatewayRuntime(environment map[string]string, stateDir, runtimeType string) bool {
	if stateDir == "" || runtimeType != "pi" {
		return false
	}
	return isManagedProfilePath(stateDir, localworkspace.EnvLookup(environment, "PI_CODING_AGENT_DIR"), managedProfileHomes...)
}

// OverlayEnvironment computes the effective Runtime discovery/execution
// environment by applying stateDir/model-source.json over base without
// restarting the Daemon. It always pins PI_CODING_AGENT_DIR to Linger's managed
// pi-home profile (never reading ~/.pi/agent or an inherited user
// PI_CODING_AGENT_DIR) and always strips legacy managed
// CODEX_HOME/CLAUDE_CONFIG_DIR paths inherited from base so subscription
// Runtimes stay unaffected.
func OverlayEnvironment(base map[string]string, stateDir string) map[string]string {
	result := maps.Clone(base)
	if result == nil {
		result = make(map[string]string)
	}
	for key, value := range result {
		if !slices.ContainsFunc(stripManagedOverlayEnvKeys, func(allowed string) bool { return strings.EqualFold(key, allowed) }) {
			continue
		}
		if strings.EqualFold(key, "CODEX_HOME") || strings.EqualFold(key, "CLAUDE_CONFIG_DIR") {
			if isManagedProfilePath(stateDir, value, managedProfileHomes...) {
				delete(result, key)
			}
			continue
		}
		if strings.EqualFold(key, "PI_CODING_AGENT_DIR") && stateDir != "" {
			delete(result, key)
		}
	}
	if piDir := ManagedPiDir(stateDir); piDir != "" {
		result["PI_CODING_AGENT_DIR"] = piDir
	}
	return result
}

// ModelSourceOptions configures a ModelSource controller.
type ModelSourceOptions struct {
	// StateDirectory holds model-source.json, byok.json, and pi-home.
	// When empty, falls back to Tool.StateDirectory.
	StateDirectory string
	Tool           *Tool
	ToolHandle     *ToolHandle
	Library        *Library
	Environment    map[string]string
	JobDirectory   string
	HTTPClient     *http.Client
	// OneShot disables long-lived in-process path proxy servers for CLI runs
	// that exit right after updating state files on disk.
	OneShot       bool
	StatusTimeout time.Duration
	TestTimeout   time.Duration
	ApplyTimeout  time.Duration
	// OnApplied runs synchronously after Apply mutates model-source.json or
	// local models so Runtime discovery and library snapshots update before
	// Apply returns to the caller. It returns each Runtime's model catalog as
	// that discovery found it, nil when discovery failed.
	OnApplied func(context.Context) map[string][]RuntimeModelOption
	// LibrarySnapshot returns the latest local-models library snapshot so Apply
	// can verify that an explicit local-model switch resolves to the requested
	// model's pi_model instead of silently keeping another loaded model.
	LibrarySnapshot func() *wire.LocalModelsSnapshot
}

// RuntimeModelOption is one model a Runtime offers, as Runtime discovery
// reports it.
type RuntimeModelOption struct {
	ID                     string
	AllowedReasoningEffort []string
	DefaultReasoningEffort string
	IsDefault              bool
}

// ModelSource inspects, probes, and switches the Computer's active model source
// (subscription runtimes, direct-Pi BYOK, or direct-Pi local models) without
// Bifrost or Python for subscription and BYOK flows.
type ModelSource struct {
	stateDir           string
	toolHandle         *ToolHandle
	library            *Library
	librarySnapshot    func() *wire.LocalModelsSnapshot
	environment        map[string]string
	jobDirectory       string
	httpClient         *http.Client
	oneShot            bool
	statusTimeout      time.Duration
	testTimeout        time.Duration
	applyTimeout       time.Duration
	onApplied          func(context.Context) map[string][]RuntimeModelOption
	mu                 sync.Mutex
	closed             bool
	byokGeneration     uint64
	settingsSyncMu     sync.RWMutex
	settingsSyncMissed atomic.Bool
	byokProxy          *byokPathProxy
	// waiting, when set, runs once a Run has noted when it started waiting
	// for mu, so a test can release the lock after every Run waits on it.
	waiting func()
}

// NewModelSource constructs a ModelSource controller.
func NewModelSource(options ModelSourceOptions) *ModelSource {
	handle := options.ToolHandle
	if handle == nil {
		if options.Tool != nil {
			handle = NewToolHandle(options.Tool)
		} else if options.Library != nil && options.Library.ToolHandle() != nil {
			handle = options.Library.ToolHandle()
		} else {
			handle = NewToolHandle(nil)
		}
	}
	stateDir := strings.TrimSpace(options.StateDirectory)
	if stateDir == "" {
		if cur := handle.Current(); cur != nil {
			stateDir = strings.TrimSpace(cur.StateDirectory)
		}
	}
	statusTimeout := options.StatusTimeout
	if statusTimeout <= 0 {
		statusTimeout = defaultModelSourceStatusTimeout
	}
	testTimeout := options.TestTimeout
	if testTimeout <= 0 {
		testTimeout = defaultByokTestTimeout
	}
	applyTimeout := options.ApplyTimeout
	if applyTimeout <= 0 {
		applyTimeout = defaultModelSourceTimeout
	}
	librarySnapshot := options.LibrarySnapshot
	if librarySnapshot == nil && options.Library != nil {
		librarySnapshot = options.Library.Snapshot
	}
	return &ModelSource{
		stateDir:        stateDir,
		toolHandle:      handle,
		library:         options.Library,
		librarySnapshot: librarySnapshot,
		environment:     maps.Clone(options.Environment),
		jobDirectory:    options.JobDirectory,
		httpClient:      options.HTTPClient,
		oneShot:         options.OneShot,
		statusTimeout:   statusTimeout,
		testTimeout:     testTimeout,
		applyTimeout:    applyTimeout,
		onApplied:       options.OnApplied,
	}
}

func (m *ModelSource) currentTool() *Tool {
	if m == nil {
		return nil
	}
	return m.toolHandle.Current()
}

// Close shuts down any in-process custom-path BYOK proxy server.
func (m *ModelSource) Close() {
	m.mu.Lock()
	m.closed = true
	m.resetByokProbeStateLocked()
	proxy := m.byokProxy
	m.byokProxy = nil
	m.mu.Unlock()
	proxy.Close()
}

func (m *ModelSource) resetByokProbeStateLocked() {
	m.byokGeneration++
	invalidateModelSourceFileCaches(m.stateDir)
}

// Status reads the Computer's current model source and redacted BYOK summary
// directly from disk without spawning Python.
func (m *ModelSource) Status(_ context.Context) (wire.ModelSourceStatus, error) {
	if m.stateDir == "" {
		return wire.ModelSourceStatus{}, &ModelSourceError{
			Code:    CodeToolNotInstalled,
			Message: "Model source state directory is not configured on this Computer.",
		}
	}
	creds, err := LoadByokCredentials(m.stateDir)
	if err != nil {
		slog.Warn("model_source.byok_credentials_invalid", "error", err)
		creds = nil
	}
	summary := ByokSummaryFrom(creds)
	if overlay := ReadOverlay(m.stateDir); overlay != nil {
		return wire.ModelSourceStatus{
			Mode:         overlay.Mode,
			Runtime:      overlay.Runtime,
			RuntimeModel: overlay.RuntimeModel,
			GatewayURL:   overlay.GatewayURL,
			Byok:         summary,
		}, nil
	}
	if m.library != nil {
		if snap := m.library.Snapshot(); snap != nil && snap.Available {
			for _, row := range snap.Models {
				if row.State == "loaded" && row.PiModel != "" {
					return wire.ModelSourceStatus{
						Mode:         "local",
						Runtime:      "pi",
						RuntimeModel: row.PiModel,
						Byok:         summary,
					}, nil
				}
			}
		}
	}
	return wire.ModelSourceStatus{
		Mode:    "subscription",
		Runtime: "claude",
		Byok:    summary,
	}, nil
}

// TestByok sends one request to the BYOK endpoint's address in its wire
// format, without persisting credentials or mutating the active model source.
func (m *ModelSource) TestByok(ctx context.Context, input wire.ByokConfigInput) (wire.ByokTestResult, error) {
	endpoint, err := ResolveByokEndpoint(m.stateDir, &input, true, true)
	if err != nil {
		return wire.ByokTestResult{}, err
	}
	runCtx, cancel := context.WithTimeout(ctx, m.testTimeout)
	defer cancel()
	// Skip the structured-output probe because TestByok discards its result and
	// must not incur an extra billed chat request.
	creds, err := probeByokUpstream(runCtx, m.httpClient, endpoint, false)
	if err != nil {
		return wire.ByokTestResult{}, err
	}
	return wire.ByokTestResult{
		Ok:            true,
		Protocol:      creds.Protocol,
		URL:           endpoint.RequestURL(),
		ModelID:       creds.ModelID,
		ContextWindow: creds.ContextWindow,
	}, nil
}

// ListByokModels lists the models a BYOK endpoint serves without persisting
// credentials.
func (m *ModelSource) ListByokModels(ctx context.Context, input wire.ByokConfigInput) (wire.ByokModelList, error) {
	endpoint, err := ResolveByokEndpoint(m.stateDir, &input, true, false)
	if err != nil {
		return wire.ByokModelList{}, err
	}
	runCtx, cancel := context.WithTimeout(ctx, m.testTimeout)
	defer cancel()
	return ListByokModels(runCtx, m.httpClient, endpoint)
}

// WithPiSettingsSync runs fn under a shared read lock that coordinates managed
// Pi settings.json writes with source apply. If source apply holds the
// exclusive write lock, WithPiSettingsSync skips fn without blocking.
func (m *ModelSource) WithPiSettingsSync(fn func()) {
	if fn == nil {
		return
	}
	if m == nil {
		fn()
		return
	}
	if !m.settingsSyncMu.TryRLock() {
		m.settingsSyncMissed.Store(true)
		return
	}
	defer m.settingsSyncMu.RUnlock()
	fn()
}

func (m *ModelSource) withSettingsSyncWriteLocked(fn func() (wire.ModelSourceStatus, error)) (wire.ModelSourceStatus, error) {
	m.settingsSyncMu.Lock()
	defer func() {
		if m.settingsSyncMissed.Swap(false) && m.library != nil {
			_, _, _ = SyncLocalPiProfile(m.stateDir, m.library.Specs(), "")
		}
		m.settingsSyncMu.Unlock()
	}()
	return fn()
}

// Apply switches the Computer's active model source and runs synchronous
// Runtime discovery when OnApplied is configured.
func (m *ModelSource) Apply(ctx context.Context, apply ModelSourceApply) (wire.ModelSourceStatus, error) {
	if m.stateDir == "" {
		return wire.ModelSourceStatus{}, &ModelSourceError{
			Code:    CodeToolNotInstalled,
			Message: "Model source state directory is not configured on this Computer.",
		}
	}
	if !isSupportedModelSourceMode(apply.Mode) {
		return wire.ModelSourceStatus{}, &ModelSourceError{
			Code:    "MODEL_SOURCE_INVALID",
			Message: "Unsupported model source mode.",
		}
	}
	if apply.Runtime != "" && !slices.Contains(provider.AllRuntimeTypes(), apply.Runtime) {
		return wire.ModelSourceStatus{}, &ModelSourceError{
			Code:    "MODEL_SOURCE_INVALID",
			Message: "Unsupported AI runtime.",
		}
	}
	if apply.Mode == "subscription" && apply.Runtime == "pi" {
		return wire.ModelSourceStatus{}, &ModelSourceError{
			Code:    "MODEL_SOURCE_INVALID",
			Message: "Pi is only available for local models and BYOK.",
		}
	}
	if apply.LocalModelID != "" && !ValidModelID(apply.LocalModelID) {
		return wire.ModelSourceStatus{}, &ModelSourceError{
			Code:    "MODEL_UNKNOWN",
			Message: "Invalid local model identifier.",
		}
	}

	if (apply.RemoteAudio && apply.RemoteKit == nil) || apply.RemoteKit != nil && (apply.Mode != "local" || apply.LocalModelID == "" || apply.Byok != nil || apply.Runtime != "" && apply.Runtime != "pi") {
		return wire.ModelSourceStatus{}, &ModelSourceError{Code: "MODEL_SOURCE_INVALID", Message: "A remote Kit requires a local model ID and Pi."}
	}
	if apply.Mode == "local" && apply.RemoteKit == nil {
		if err := m.toolHandle.activate(ctx, true); err != nil {
			return wire.ModelSourceStatus{}, &ModelSourceError{Code: CodeToolFailed, Message: "Could not prepare the LocalModels Kit."}
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	persistedPaths := provider.PersistedRuntimePaths(m.stateDir, SavedRuntimePaths(m.stateDir), apply.RuntimePaths)

	applyDeadline := time.Now().Add(m.applyTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(applyDeadline) {
		applyDeadline = ctxDeadline
	}
	workDeadline := applyDeadline
	if m.onApplied != nil && time.Until(applyDeadline) > 2*defaultOnAppliedReserve {
		workDeadline = applyDeadline.Add(-defaultOnAppliedReserve)
	}
	runCtx, cancel := context.WithDeadline(ctx, workDeadline)
	defer cancel()
	status, err := func() (wire.ModelSourceStatus, error) {
		switch apply.Mode {
		case "subscription":
			return m.withSettingsSyncWriteLocked(func() (wire.ModelSourceStatus, error) {
				return m.applySubscriptionLocked(runCtx, apply.Runtime, persistedPaths)
			})
		case "byok":
			return m.applyByokLocked(runCtx, apply.Byok, persistedPaths)
		case "local":
			if apply.RemoteKit != nil {
				spec, err := apply.RemoteKit.remoteSpec(runCtx, apply.LocalModelID, apply.RemoteAudio, true)
				if err != nil {
					return wire.ModelSourceStatus{}, &ModelSourceError{Code: CodeToolFailed, Message: "Kit did not offer this loaded chat model.", Retryable: true}
				}
				return m.withSettingsSyncWriteLocked(func() (wire.ModelSourceStatus, error) {
					return m.saveRemoteLocked(spec, persistedPaths, apply.RemoteAudio)
				})
			}
			return m.withSettingsSyncWriteLocked(func() (wire.ModelSourceStatus, error) {
				return m.applyLocalLocked(runCtx, apply.LocalModelID, persistedPaths)
			})
		default:
			return wire.ModelSourceStatus{}, &ModelSourceError{
				Code:    "MODEL_SOURCE_INVALID",
				Message: "Unsupported model source mode.",
			}
		}
	}()
	if err != nil {
		return wire.ModelSourceStatus{}, err
	}

	var catalogs map[string][]RuntimeModelOption
	if m.onApplied != nil {
		if remaining := time.Until(applyDeadline); remaining > 0 {
			// model-source.json is already updated on disk; run Runtime
			// discovery within the remaining Apply budget without inheriting cancel.
			refreshBudget := min(m.statusTimeout, defaultOnAppliedMax, remaining)
			refreshCtx, refreshCancel := context.WithTimeout(context.WithoutCancel(ctx), refreshBudget)
			catalogs = m.onApplied(refreshCtx)
			refreshCancel()
		}
	}
	explicitLocalTarget := apply.Mode == "local" && apply.LocalModelID != ""
	returnedModel := strings.TrimSpace(status.RuntimeModel)
	var expectedPiModel string
	var snapshotMismatch bool
	if apply.RemoteKit != nil {
		expectedPiModel = apply.RemoteKit.remoteProvider(apply.LocalModelID) + "/" + apply.LocalModelID
	} else {
		expectedPiModel, snapshotMismatch = m.verifyLocalModelTarget(apply.LocalModelID, returnedModel)
	}
	resolvedModel, resolvedEffort := agentRuntimeModel(status.Mode, status.Runtime, returnedModel, catalogs[status.Runtime], explicitLocalTarget)
	if explicitLocalTarget {
		if status.Mode != "local" || !isLocalRuntimeModel(returnedModel) || snapshotMismatch ||
			resolvedModel == "" || resolvedModel != returnedModel ||
			(expectedPiModel != "" && !sameLocalPiModel(resolvedModel, expectedPiModel)) {
			slog.Warn("model_source.target_mismatch",
				"mode", apply.Mode,
				"runtime", status.Runtime,
				"requested_model", redact.Text(apply.LocalModelID),
				"expected_runtime_model", redact.Text(expectedPiModel),
				"returned_runtime_model", redact.Text(returnedModel),
				"resolved_runtime_model", redact.Text(resolvedModel),
			)
			return wire.ModelSourceStatus{}, &ModelSourceError{
				Code:      "MODEL_SOURCE_FAILED",
				Message:   "The Computer could not switch to the requested local model.",
				Retryable: true,
			}
		}
	}
	status.RuntimeModel, status.ReasoningEffort = resolvedModel, resolvedEffort
	return status, nil
}

// verifyLocalModelTarget checks the runtime_model returned by `apply`
// against the refreshed library snapshot for an explicit local model ID. It
// returns the requested model's expected pi_model (when known) and whether the
// returned runtime_model contradicts the library state.
func (m *ModelSource) verifyLocalModelTarget(requestedID, returnedModel string) (string, bool) {
	if requestedID == "" || m.librarySnapshot == nil {
		return "", false
	}
	snapshot := m.librarySnapshot()
	if snapshot == nil || !snapshot.Available {
		return "", false
	}
	var expectedPiModel string
	foundRequested := false
	otherClaimsReturned := false
	for _, row := range snapshot.Models {
		piModel := strings.TrimSpace(row.PiModel)
		if row.ID == requestedID {
			foundRequested = true
			expectedPiModel = piModel
			continue
		}
		if returnedModel != "" && piModel != "" && sameLocalPiModel(piModel, returnedModel) {
			otherClaimsReturned = true
		}
	}
	if foundRequested {
		if expectedPiModel == "" || !sameLocalPiModel(returnedModel, expectedPiModel) {
			return expectedPiModel, true
		}
		return expectedPiModel, false
	}
	return "", otherClaimsReturned
}

func (m *ModelSource) stopByokProxyLocked() {
	if m.byokProxy != nil {
		m.byokProxy.Close()
		m.byokProxy = nil
	}
}

func (m *ModelSource) unloadLocalModelsLocked(ctx context.Context) {
	if m.library != nil {
		m.library.UnloadAllLoaded(ctx)
		return
	}
	tool := m.currentTool()
	if tool == nil || !tool.installed() {
		return
	}
	session := oneShotLibrary(tool, m.environment, m.jobDirectory)
	defer session.Close()
	stdout, exitCode, err := session.runOnce(ctx, Action{Name: ActionRefresh})
	if err != nil || exitCode != 0 {
		return
	}
	snapshot, _, err := mapStatusWithSpecs(stdout, time.Now())
	if err != nil {
		return
	}
	for _, row := range snapshot.Models {
		if row.State == "loaded" {
			_, _, _ = session.runOnce(ctx, Action{Name: ActionUnload, Model: row.ID})
		}
	}
	_, _, _ = SyncLocalPiProfile(m.stateDir, nil, "")
}

func (m *ModelSource) applySubscriptionLocked(ctx context.Context, runtimeName string, previousPaths map[string]string) (wire.ModelSourceStatus, error) {
	m.stopByokProxyLocked()
	_ = RemoveProxyByokPiProvider(m.stateDir)
	targetRuntime := runtimeName
	if targetRuntime == "" {
		if overlay := ReadOverlay(m.stateDir); overlay != nil && overlay.Runtime != "" && overlay.Runtime != "pi" {
			targetRuntime = overlay.Runtime
		} else {
			targetRuntime = "claude"
		}
	}
	m.unloadLocalModelsLocked(ctx)
	// Apply holds settingsSyncMu.Lock(), so Library.Refresh inside
	// unloadLocalModelsLocked skips its TryRLock sync and marks
	// settingsSyncMissed; clear the flag before reading Specs() so we avoid a
	// redundant write on unlock while still draining any subsequent refresh.
	m.settingsSyncMissed.Store(false)
	var remainingSpecs []DirectPiModelSpec
	if m.library != nil {
		remainingSpecs = m.library.Specs()
	}
	_, _, _ = syncLocalPiProfileWithMode(m.stateDir, remainingSpecs, "", false)
	if err := WriteModelSourceState(m.stateDir, storedModelSourceFile{
		Schema:       modelSourceSchema,
		Mode:         "subscription",
		Runtime:      targetRuntime,
		RuntimeModel: "",
		GatewayURL:   nil,
		Environment:  map[string]string{},
		RuntimePaths: previousPaths,
	}); err != nil {
		return wire.ModelSourceStatus{}, err
	}
	creds, _ := LoadByokCredentials(m.stateDir)
	return wire.ModelSourceStatus{
		Mode:    "subscription",
		Runtime: targetRuntime,
		Byok:    ByokSummaryFrom(creds),
	}, nil
}

func (m *ModelSource) applyByokLocked(ctx context.Context, input *wire.ByokConfigInput, previousPaths map[string]string) (wire.ModelSourceStatus, error) {
	endpoint, err := ResolveByokEndpoint(m.stateDir, input, false, true)
	if err != nil {
		return wire.ModelSourceStatus{}, err
	}
	// Run the remote network probe before locking settingsSyncMu so concurrent
	// local-model library loads/unloads are not blocked from syncing models.json.
	creds, err := ProbeByokUpstream(ctx, m.httpClient, endpoint)
	if err != nil {
		return wire.ModelSourceStatus{}, err
	}
	return m.withSettingsSyncWriteLocked(func() (wire.ModelSourceStatus, error) {
		m.resetByokProbeStateLocked()
		if err := SaveByokCredentials(m.stateDir, creds); err != nil {
			return wire.ModelSourceStatus{}, err
		}
		return m.materializeByokLocked(creds, previousPaths)
	})
}

func (m *ModelSource) ensureByokTargetLocked(creds ByokCredentials) (piBaseURL, piAPI string, gatewayURL *string, err error) {
	piBaseURL, piAPI, direct := DirectPiByokTarget(creds)
	if direct {
		m.stopByokProxyLocked()
		return piBaseURL, piAPI, nil, nil
	}
	if !m.oneShot {
		if m.byokProxy == nil || !m.byokProxy.Matches(creds) {
			m.stopByokProxyLocked()
			var transport http.RoundTripper
			if m.httpClient != nil {
				transport = m.httpClient.Transport
			}
			proxy, startErr := startByokPathProxy(creds, transport)
			if startErr != nil {
				return "", "", nil, startErr
			}
			m.byokProxy = proxy
		}
		gw := m.byokProxy.GatewayURL()
		return m.byokProxy.PiBaseURL(creds.Protocol), piAPI, &gw, nil
	}
	// One-shot CLI runs exit right after saving state; the resident Daemon
	// binds its loopback path proxy on startup from saved byok.json.
	return creds.BaseURL + creds.Path, piAPI, nil, nil
}

func (m *ModelSource) materializeByokLocked(creds ByokCredentials, previousPaths map[string]string) (wire.ModelSourceStatus, error) {
	piBaseURL, piAPI, gatewayURL, err := m.ensureByokTargetLocked(creds)
	if err != nil {
		return wire.ModelSourceStatus{}, err
	}
	piDir, runtimeModel, err := WriteByokPiProfile(m.stateDir, creds, piBaseURL, piAPI)
	if err != nil {
		return wire.ModelSourceStatus{}, err
	}
	if err := WriteModelSourceState(m.stateDir, storedModelSourceFile{
		Schema:       modelSourceSchema,
		Mode:         "byok",
		Runtime:      "pi",
		RuntimeModel: runtimeModel,
		ModelLabel:   creds.ModelID,
		GatewayURL:   gatewayURL,
		Environment:  map[string]string{"PI_CODING_AGENT_DIR": piDir},
		RuntimePaths: previousPaths,
	}); err != nil {
		return wire.ModelSourceStatus{}, err
	}
	status := wire.ModelSourceStatus{
		Mode:         "byok",
		Runtime:      "pi",
		RuntimeModel: runtimeModel,
		Byok:         ByokSummaryFrom(&creds),
	}
	if gatewayURL != nil {
		status.GatewayURL = *gatewayURL
	}
	return status, nil
}

func (m *ModelSource) applyLocalLocked(ctx context.Context, localModelID string, previousPaths map[string]string) (wire.ModelSourceStatus, error) {
	tool := m.currentTool()
	if tool == nil || !tool.installed() {
		return wire.ModelSourceStatus{}, &ModelSourceError{
			Code:    CodeToolNotInstalled,
			Message: "The localmodels tool is not installed on this Computer.",
		}
	}

	var snapshot wire.LocalModelsSnapshot
	var specs []DirectPiModelSpec
	preferredPiModel := ""
	if m.library != nil {
		if localModelID != "" {
			if err := m.library.EnsureLoadedByID(ctx, localModelID); err != nil {
				return wire.ModelSourceStatus{}, mapLocalLoadError(err)
			}
		}
		var fastOK bool
		specs, preferredPiModel, fastOK = m.library.FastLoadedSpecsForApply(ctx, localModelID)
		if !fastOK {
			snapshot = m.library.Refresh(ctx)
			if !snapshot.Available {
				return wire.ModelSourceStatus{}, unavailableSnapshotError(snapshot)
			}
			// Clear any missed-sync marker set by our own Refresh above before
			// snapshotting Specs() so unlock does not rewrite models.json twice.
			m.settingsSyncMissed.Store(false)
			specs = m.library.Specs()
		} else {
			m.settingsSyncMissed.Store(false)
		}
	} else {
		session := oneShotLibrary(tool, m.environment, m.jobDirectory)
		defer session.Close()
		var readErr error
		snapshot, specs, readErr = m.readOneShotLocalStatusLocked(ctx, session)
		if readErr != nil {
			return wire.ModelSourceStatus{}, readErr
		}
		if localModelID != "" && !snapshotHasLoadedModel(snapshot, localModelID) {
			if err := loadLocalModelOneShotLocked(ctx, session, localModelID); err != nil {
				return wire.ModelSourceStatus{}, err
			}
			snapshot, specs, readErr = m.readOneShotLocalStatusLocked(ctx, session)
			if readErr != nil {
				return wire.ModelSourceStatus{}, readErr
			}
		}
	}

	if m.oneShot && tool.hasModelServer() {
		specs = kitChatSpecs(specs, snapshot.Models)
	}
	if localModelID != "" && preferredPiModel == "" {
		for _, row := range snapshot.Models {
			if row.ID == localModelID && row.PiModel != "" {
				preferredPiModel = row.PiModel
				break
			}
		}
	}
	if localModelID != "" && preferredPiModel == "" {
		return wire.ModelSourceStatus{}, &ModelSourceError{Code: CodeToolFailed, Message: "This model has no compatible Kit chat endpoint."}
	}
	if m.oneShot && tool.hasModelServer() {
		// Only the resident Daemon can publish a live supervised endpoint.
		// Persist the selection without seeding Pi with an engine credential.
		if preferredPiModel == "" && len(specs) > 0 {
			preferredPiModel = slices.MinFunc(specs, func(a, b DirectPiModelSpec) int { return cmp.Compare(a.PiModel, b.PiModel) }).PiModel
		}
		creds, _ := LoadByokCredentials(m.stateDir)
		return m.persistLocalLocked(ManagedPiDir(m.stateDir), preferredPiModel, previousPaths, creds, false)
	}
	if preferredPiModel == "" && len(specs) > 0 && IsRemoteKitModel(readManagedPiSettings(ManagedPiDir(m.stateDir)).DefaultProvider) {
		preferredPiModel = specs[0].PiModel
	}

	return m.saveLocalLocked(specs, preferredPiModel, previousPaths, false)
}

func (m *ModelSource) saveLocalLocked(specs []DirectPiModelSpec, preferredPiModel string, previousPaths map[string]string, remoteAudio bool) (wire.ModelSourceStatus, error) {
	creds, _ := LoadByokCredentials(m.stateDir)
	if creds != nil {
		if piBaseURL, piAPI, _, targetErr := m.ensureByokTargetLocked(*creds); targetErr == nil {
			_, _, _ = SyncByokProviderOnly(m.stateDir, *creds, piBaseURL, piAPI)
		}
	}
	piDir, activePiModel, err := syncLocalPiProfileInternal(m.stateDir, specs, preferredPiModel, false, !IsRemoteKitModel(preferredPiModel))
	if err != nil {
		return wire.ModelSourceStatus{}, &ModelSourceError{
			Code:      CodeToolFailed,
			Message:   "Could not update the local Pi model configuration.",
			Retryable: true,
		}
	}
	if activePiModel == "" && preferredPiModel != "" {
		activePiModel = preferredPiModel
	}
	return m.persistLocalLocked(piDir, activePiModel, previousPaths, creds, remoteAudio)
}

func (m *ModelSource) persistLocalLocked(piDir, activePiModel string, previousPaths map[string]string, creds *ByokCredentials, remoteAudio bool) (wire.ModelSourceStatus, error) {
	if err := WriteModelSourceState(m.stateDir, storedModelSourceFile{
		Schema:       modelSourceSchema,
		Mode:         "local",
		Runtime:      "pi",
		RuntimeModel: activePiModel,
		RemoteAudio:  remoteAudio,
		GatewayURL:   nil,
		Environment:  map[string]string{"PI_CODING_AGENT_DIR": piDir},
		RuntimePaths: previousPaths,
	}); err != nil {
		return wire.ModelSourceStatus{}, err
	}
	return wire.ModelSourceStatus{
		Mode:         "local",
		Runtime:      "pi",
		RuntimeModel: activePiModel,
		Byok:         ByokSummaryFrom(creds),
	}, nil
}

func snapshotHasLoadedModel(snapshot wire.LocalModelsSnapshot, modelID string) bool {
	for _, row := range snapshot.Models {
		if row.ID == modelID && row.State == "loaded" && row.Endpoint != nil && row.Endpoint.BaseURL != "" {
			return true
		}
	}
	return false
}

func (m *ModelSource) readOneShotLocalStatusLocked(ctx context.Context, session *Library) (wire.LocalModelsSnapshot, []DirectPiModelSpec, error) {
	stdout, exitCode, err := session.runOnce(ctx, Action{Name: ActionRefresh})
	if err != nil || exitCode != 0 {
		return wire.LocalModelsSnapshot{}, nil, &ModelSourceError{
			Code:      CodeToolFailed,
			Message:   "Could not read local model library status on this Computer.",
			Retryable: true,
		}
	}
	snapshot, parsedSpecs, err := mapStatusWithSpecs(stdout, time.Now())
	if err != nil {
		return wire.LocalModelsSnapshot{}, nil, &ModelSourceError{
			Code:      CodeToolFailed,
			Message:   "Local model library status did not match its contract.",
			Retryable: true,
		}
	}
	return snapshot, specsFromSnapshot(m.stateDir, snapshot, parsedSpecs), nil
}

func loadLocalModelOneShotLocked(ctx context.Context, session *Library, modelID string) error {
	stdout, exitCode, err := session.runOnce(ctx, Action{Name: ActionLoad, Model: modelID})
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return &ModelSourceError{Code: "MODEL_SOURCE_TIMEOUT", Message: "Timed out loading the local model.", Retryable: true}
		}
		return &ModelSourceError{Code: CodeToolFailed, Message: "Could not load the local model on this Computer.", Retryable: true}
	}
	doc := lastJSONDocument(stdout)
	if event, ok := parseEvent(doc); ok && event.Event == "error" {
		refusal := event.refusal()
		return &ModelSourceError{
			Code:      refusal.Code,
			Message:   sanitizeModelSourceMessage(refusal.Detail, "Could not load the local model on this Computer.", ""),
			Retryable: refusal.Code == "NETWORK_UNAVAILABLE" || refusal.Code == "ENGINE_START_FAILED",
		}
	}
	if exitCode != 0 {
		return &ModelSourceError{Code: CodeToolFailed, Message: "Could not load the local model on this Computer.", Retryable: true}
	}
	return nil
}

func mapLocalLoadError(err error) error {
	var loadErr *LocalModelLoadError
	if errors.As(err, &loadErr) {
		return &ModelSourceError{
			Code:      loadErr.Code,
			Message:   loadErr.Error(),
			Retryable: loadErr.Code == CodeLoadTimeout,
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &ModelSourceError{Code: "MODEL_SOURCE_TIMEOUT", Message: "Timed out loading the local model.", Retryable: true}
	}
	return &ModelSourceError{Code: CodeToolFailed, Message: "Could not load the local model on this Computer.", Retryable: true}
}

func unavailableSnapshotError(snapshot wire.LocalModelsSnapshot) error {
	code := CodeToolFailed
	detail := "Could not read local models on this Computer."
	if snapshot.Reason != nil {
		if snapshot.Reason.Code != "" {
			code = snapshot.Reason.Code
		}
		if snapshot.Reason.Detail != "" {
			detail = snapshot.Reason.Detail
		}
	}
	return &ModelSourceError{Code: code, Message: detail, Retryable: code == CodeToolFailed}
}

// IsByokRuntimeModel reports whether id names a Daemon-managed BYOK model.
func IsByokRuntimeModel(id string) bool {
	return id == "localmodels-byok" ||
		strings.HasSuffix(id, "/localmodels-byok") ||
		strings.HasPrefix(id, "localmodels-byok/")
}

// An explicit server URL is independent, including a loopback URL.
func (s *OverlayState) usesIndependentKit() bool {
	return s != nil && s.Mode == "local" && IsRemoteKitModel(s.RuntimeModel)
}

// UsesLocalKit reports whether startup must prepare an on-device deployment.
func (s *OverlayState) UsesLocalKit() bool {
	return s != nil && s.Mode == "local" && !IsRemoteKitModel(s.RuntimeModel)
}

// IsLocalRuntimeModel reports whether id names a Daemon-managed local model.
func IsLocalRuntimeModel(id string) bool {
	return !IsByokRuntimeModel(id) &&
		(strings.HasPrefix(id, localPiProviderPrefix) ||
			strings.HasPrefix(id, "localmodels/") ||
			strings.HasPrefix(id, "localmodels-library/"))
}

func isByokRuntimeModel(id string) bool  { return IsByokRuntimeModel(id) }
func isLocalRuntimeModel(id string) bool { return IsLocalRuntimeModel(id) }

// agentRuntimeModel picks the model the Computer's Agents run after a switch:
// the target model when the Runtime's catalog offers it, else a mode-compatible
// default or catalog entry. In local mode only localmodels-lib-*, localmodels/,
// and localmodels-library/ models are eligible; if none exist, an empty model ID
// is returned so TeamHub refuses rather than routing Agents to a cloud model.
// When explicitLocalTarget is true, local mode refuses to fall back to another
// local model if the requested target is missing from a discovered catalog. In
// subscription mode stale localmodels-byok entries are excluded. A non-local
// Runtime without a catalog runs the target model, or its host default under
// the id Agent Service and TeamHub use for it. The effort is the model's
// default, else its first allowed one, because a model that offers efforts
// needs one.
func agentRuntimeModel(mode, runtime, target string, catalog []RuntimeModelOption, explicitLocalTarget bool) (string, string) {
	if mode == "local" {
		if !isLocalRuntimeModel(target) {
			target = ""
		}
		if explicitLocalTarget {
			if target == "" {
				return "", ""
			}
			if catalog == nil {
				return target, ""
			}
			index := slices.IndexFunc(catalog, func(model RuntimeModelOption) bool {
				return isLocalRuntimeModel(model.ID) && model.ID == target
			})
			if index < 0 {
				return "", ""
			}
			model := catalog[index]
			return model.ID, ResolveLocalDefaultEffort(model.AllowedReasoningEffort, model.DefaultReasoningEffort)
		}
		localCandidates := make([]RuntimeModelOption, 0, len(catalog))
		for _, model := range catalog {
			if isLocalRuntimeModel(model.ID) {
				localCandidates = append(localCandidates, model)
			}
		}
		if len(localCandidates) == 0 {
			if target != "" {
				return target, ""
			}
			return "", ""
		}
		index := slices.IndexFunc(localCandidates, func(model RuntimeModelOption) bool { return target != "" && model.ID == target })
		if index < 0 {
			index = slices.IndexFunc(localCandidates, func(model RuntimeModelOption) bool { return model.IsDefault })
		}
		if index < 0 {
			index = 0
		}
		model := localCandidates[index]
		return model.ID, ResolveLocalDefaultEffort(model.AllowedReasoningEffort, model.DefaultReasoningEffort)
	}
	avoidByok := mode == "subscription"
	if avoidByok && isByokRuntimeModel(target) {
		target = ""
	}
	candidates := catalog
	if avoidByok && len(catalog) > 0 {
		filtered := make([]RuntimeModelOption, 0, len(catalog))
		for _, model := range catalog {
			if !isByokRuntimeModel(model.ID) {
				filtered = append(filtered, model)
			}
		}
		candidates = filtered
	}
	if len(candidates) == 0 {
		if target != "" {
			return target, ""
		}
		return runtime + "-default", ""
	}
	index := slices.IndexFunc(candidates, func(model RuntimeModelOption) bool { return target != "" && model.ID == target })
	if index < 0 {
		index = max(0, slices.IndexFunc(candidates, func(model RuntimeModelOption) bool { return model.IsDefault }))
	}
	model := candidates[index]
	if mode == "byok" && isByokRuntimeModel(model.ID) && strings.TrimSpace(model.DefaultReasoningEffort) == "" {
		model.DefaultReasoningEffort = "none"
	}
	return model.ID, ResolveLocalDefaultEffort(model.AllowedReasoningEffort, model.DefaultReasoningEffort)
}

// Only carry live paths when repairing profiles written by older installers.
func (m *ModelSource) readExecutableRuntimePaths() map[string]string {
	return provider.ExecutableRuntimePaths(SavedRuntimePaths(m.stateDir))
}

// SavedRuntimePaths reads existing path hints without resolving or probing executables.
func SavedRuntimePaths(stateDir string) map[string]string {
	if overlay := ReadOverlay(stateDir); overlay != nil {
		return overlay.RuntimePaths
	}
	return nil
}

// lastJSONDocument extracts the final JSON object from stdout, tolerating
// preceding JSONL progress events, pretty-printed multi-line JSON objects, and
// non-JSON prefix lines emitted before the terminal document.
func lastJSONDocument(stdout []byte) []byte {
	trimmed := bytes.TrimSpace(stdout)
	if len(trimmed) == 0 {
		return nil
	}
	var last []byte
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	for {
		var raw json.RawMessage
		err := dec.Decode(&raw)
		if err == nil {
			candidate := bytes.TrimSpace(raw)
			if len(candidate) > 0 && candidate[0] == '{' {
				last = candidate
			}
			continue
		}
		if errors.Is(err, io.EOF) {
			return last
		}
		offset := int(dec.InputOffset())
		if offset >= len(trimmed) {
			return last
		}
		next := bytes.IndexByte(trimmed[offset:], '{')
		if next < 0 {
			return last
		}
		if next == 0 {
			offset++
			if offset >= len(trimmed) {
				return last
			}
			next = bytes.IndexByte(trimmed[offset:], '{')
			if next < 0 {
				return last
			}
		}
		trimmed = trimmed[offset+next:]
		dec = json.NewDecoder(bytes.NewReader(trimmed))
	}
}

const (
	maxModelSourceMessageRunes = 500
	// Match TeamHub's safeComputerMessage byte limit so multi-byte upstream
	// errors are trimmed on a rune boundary instead of discarded wholesale.
	maxModelSourceMessageBytes = 1024
)

var modelSourceURLQueryPattern = regexp.MustCompile(`(?i)(\b[a-z][a-z0-9+.-]*://[^\s?#"'\)\]}]+)\?[^\s"'<>)\]}]*`)

// sanitizeModelSourceMessage removes the submitted BYOK secret, URL query
// strings, and recognizable credentials before an error message is logged or
// leaves the Computer.
func sanitizeModelSourceMessage(raw, fallback, secret string) string {
	scrubbed := strings.TrimSpace(raw)
	if scrubbed == "" {
		return fallback
	}
	scrubbed = redactSecret(scrubbed, secret)
	scrubbed = modelSourceURLQueryPattern.ReplaceAllString(scrubbed, "${1}?[REDACTED]")
	scrubbed = redact.Text(scrubbed)
	cleaned := strings.Join(strings.Fields(scrubbed), " ")
	if cleaned == "" {
		return fallback
	}
	clipped := strings.TrimSpace(clipUTF8Bytes(clip(cleaned, maxModelSourceMessageRunes), maxModelSourceMessageBytes))
	if clipped == "" {
		return fallback
	}
	return clipped
}

func clipUTF8Bytes(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	cut := 0
	for i := range text {
		if i > limit {
			break
		}
		cut = i
	}
	return text[:cut]
}

func redactSecret(text, secret string) string {
	trimmed := strings.TrimSpace(secret)
	if trimmed == "" || text == "" {
		return text
	}
	if secret != trimmed {
		text = strings.ReplaceAll(text, secret, "[REDACTED]")
	}
	return strings.ReplaceAll(text, trimmed, "[REDACTED]")
}
