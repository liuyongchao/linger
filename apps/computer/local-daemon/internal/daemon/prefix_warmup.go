package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	lingercontext "github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/linger/context"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/localmodels"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/native"
)

const (
	defaultPrefixWarmupTimeout = 2 * time.Minute
	defaultPrefixFetchTimeout  = 15 * time.Second
	defaultDiskIdleWaitTimeout = 10 * time.Minute
	maxDiskPinPreemptions      = 5
	maxStaticPrefixBundleBytes = 4 << 20
)

var defaultPrefixFetchClient = &http.Client{
	Timeout: defaultPrefixFetchTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

type staticPrefixVariants struct {
	Full    string `json:"full"`
	Compact string `json:"compact"`
	Minimal string `json:"minimal,omitempty"`
}

type staticPrefixBundle struct {
	Version                      int    `json:"version"`
	Marker                       string `json:"marker"`
	MinimalMaxContextTokens      int    `json:"minimal_max_context_tokens,omitempty"`
	LocalMinimalMaxContextTokens int    `json:"local_minimal_max_context_tokens,omitempty"`
	CompactMaxContextTokens      int    `json:"compact_max_context_tokens"`
	Prefixes                     struct {
		Meta     staticPrefixVariants `json:"meta"`
		AlterEgo staticPrefixVariants `json:"alter_ego"`
	} `json:"prefixes"`
	Voice *staticVoicePrefix `json:"voice,omitempty"`
}

// staticVoicePrefix is the system prompt of a Standard (Cascaded) Live call.
// Everything before Anchor is the same for every call.
type staticVoicePrefix struct {
	Instructions string `json:"instructions"`
	Anchor       string `json:"anchor"`
	Effort       string `json:"effort"`
}

// RoomPrefixWarmupRequest holds the resolved Pi inputs for one detached
// Layer-2 cold-Room ephemeral prefix warm-up turn.
type RoomPrefixWarmupRequest struct {
	Request      native.PiWarmupRequest
	Model        string
	Effort       string
	Engine       string
	WorkingDir   string
	SkillsDir    string
	SystemPrompt string
}

// PrefixWarmupRunner fetches deployment-level static system-prompt prefixes
// from Agent Service and pre-fills them into eligible loaded models via Pi.
type PrefixWarmupRunner struct {
	ContentURL           func() string
	PiInstallation       func() (lingercontext.ProviderInstallation, bool)
	ManagedMCPExtension  string
	ServiceCommand       []string
	ToolGuide            string
	HostEnvironmentGuide string
	TeamHubCLI           bool
	WindowsGitBashPath   string
	WindowsGitBashReport func() *bool
	ContextViewsDir      string
	DisableMicroPrefix   bool
	PinnedSkills         *native.PinnedMinimalSkillsCache
	TempBase             string
	HTTPClient           *http.Client
	Timeout              time.Duration
	DiskIdleWaitTimeout  time.Duration
	WarmupMCPServers     func(ctx context.Context) (json.RawMessage, func(), error)
	RunWarmup            func(ctx context.Context, profile native.Profile, dir, instructionsFile, model, effort string, request native.PiWarmupRequest, mcpConfig json.RawMessage) error
	RunWarmupWithOptions func(ctx context.Context, profile native.Profile, opts native.PiPrefixWarmupOptions, instructionsFile, model, effort string, request native.PiWarmupRequest, mcpConfig json.RawMessage) (int, error)
}

// idlePrefixStep is one low-priority prefill that yields to user leases.
type idlePrefixStep struct {
	pinBase, effort string
	run             func(context.Context) error
}

// Warmup runs the Kit's prefill plan for Meta and AlterEgo through Pi, then
// prefills the live voice prompt. Disk steps yield to user leases. A missing
// prerequisite returns (false, nil) so a later refresh can retry.
func (r *PrefixWarmupRunner) Warmup(ctx context.Context, target localmodels.PrefixWarmupTarget) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if strings.TrimSpace(target.PiModel) == "" {
		return true, nil
	}
	if target.Plan == nil || len(target.Plan.Steps) == 0 || strings.TrimSpace(r.ManagedMCPExtension) == "" {
		r.PinnedSkills.Invalidate(target.PiModel)
		return true, nil
	}
	if r.ContentURL == nil || r.PiInstallation == nil {
		return false, nil
	}
	contentURL := strings.TrimRight(strings.TrimSpace(r.ContentURL()), "/")
	if contentURL == "" {
		return false, nil
	}
	install, ok := r.PiInstallation()
	if !ok || strings.TrimSpace(install.ExecutablePath) == "" {
		return false, nil
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	// Reserve a generation without clearing any already-persisted pin so
	// transient fetch/probe failures before PolyStrata warm-up do not wipe a
	// still-valid on-disk pin.
	gen := r.PinnedSkills.Reserve(target.PiModel)

	activeGitBashPath := strings.TrimSpace(r.WindowsGitBashPath)
	var queryGitBash *bool
	if r.WindowsGitBashReport != nil {
		report := r.WindowsGitBashReport()
		if report == nil || !*report {
			activeGitBashPath = ""
		}
		if report != nil {
			enabled := *report && activeGitBashPath != ""
			queryGitBash = &enabled
		}
	} else if activeGitBashPath != "" {
		enabled := true
		queryGitBash = &enabled
	}
	bundle, supported, err := r.staticPrefixes(ctx, contentURL, queryGitBash)
	if err != nil {
		return false, err
	}
	if !supported {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		r.PinnedSkills.ClearIfGen(target.PiModel, gen)
		return true, nil
	}

	first, idle := target.Plan.Steps[0], target.Plan.Steps[1:]
	if err := ctx.Err(); err != nil {
		return false, err
	}

	minimalLimit := bundle.MinimalMaxContextTokens
	if native.IsManagedLocalPiModel(target.PiModel) && bundle.LocalMinimalMaxContextTokens > 0 {
		minimalLimit = bundle.LocalMinimalMaxContextTokens
	}
	useMinimal := minimalLimit > 0 && target.ContextTokens > 0 &&
		target.ContextTokens <= uint64(minimalLimit) &&
		strings.TrimSpace(bundle.Prefixes.Meta.Minimal) != "" &&
		strings.TrimSpace(bundle.Prefixes.AlterEgo.Minimal) != ""
	useCompact := target.ContextTokens > 0 && target.ContextTokens <= uint64(bundle.CompactMaxContextTokens)
	metaPrefix := bundle.Prefixes.Meta.Full
	alterEgoPrefix := bundle.Prefixes.AlterEgo.Full
	if useMinimal {
		metaPrefix = bundle.Prefixes.Meta.Minimal
		alterEgoPrefix = bundle.Prefixes.AlterEgo.Minimal
	} else if useCompact {
		metaPrefix = bundle.Prefixes.Meta.Compact
		alterEgoPrefix = bundle.Prefixes.AlterEgo.Compact
	}

	guides := lingercontext.PiDaemonStaticGuides(r.ServiceCommand, r.ToolGuide, r.HostEnvironmentGuide, true, true, r.TeamHubCLI, activeGitBashPath != "")
	contextWindow := 0
	if target.ContextTokens <= uint64(math.MaxInt) {
		contextWindow = int(target.ContextTokens)
	}
	useMinimalSkills := useMinimal && native.UsesMinimalSkillIndexForModel(target.PiModel, "", contextWindow, r.DisableMicroPrefix)
	var pinnedSkills []native.PiSkillEntry
	if useMinimalSkills && strings.TrimSpace(r.ContextViewsDir) != "" {
		pinnedSkills = native.DiscoverCommonMinimalSkills(r.ContextViewsDir)
	}
	if skillBlock := native.FormatPiMinimalSkillIndex(pinnedSkills); skillBlock != "" {
		guides = append(guides, skillBlock)
	}
	if r.TempBase != "" {
		if err := os.MkdirAll(r.TempBase, 0o700); err != nil {
			return false, fmt.Errorf("create prefix warm-up temp root: %w", err)
		}
	}
	workDir, err := os.MkdirTemp(r.TempBase, "prefix-warmup-*")
	if err != nil {
		return false, fmt.Errorf("create prefix warm-up directory: %w", err)
	}
	defer os.RemoveAll(workDir)

	timeout := r.Timeout
	if timeout <= 0 {
		timeout = defaultPrefixWarmupTimeout
	}

	type preparedPrefix struct {
		pinBase          string
		instructionsPath string
	}
	prepared := make([]preparedPrefix, 0, 2)
	for _, entry := range []struct {
		pinBase string
		prefix  string
	}{
		{pinBase: "linger-meta", prefix: metaPrefix},
		{pinBase: "linger-alter-ego", prefix: alterEgoPrefix},
	} {
		assembled := lingercontext.AssembleWarmupSystemPrompt(entry.prefix, guides)
		if assembled == "" {
			continue
		}
		instructionsPath := filepath.Join(workDir, entry.pinBase+".md")
		if err := os.WriteFile(instructionsPath, []byte(assembled), 0o600); err != nil {
			return false, fmt.Errorf("write prefix warm-up instructions: %w", err)
		}
		prepared = append(prepared, preparedPrefix{
			pinBase:          entry.pinBase,
			instructionsPath: instructionsPath,
		})
	}
	if len(prepared) == 0 {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		r.PinnedSkills.ClearIfGen(target.PiModel, gen)
		return true, nil
	}

	var mcpConfig json.RawMessage
	if r.WarmupMCPServers != nil {
		var closeMCP func()
		mcpConfig, closeMCP, err = r.WarmupMCPServers(ctx)
		if err != nil {
			return false, err
		}
		if closeMCP != nil {
			defer closeMCP()
		}
	}

	profile := native.Profile{
		LocalEngine:         target.EngineFamily,
		Program:             install.ExecutablePath,
		Env:                 install.Environment,
		Logger:              slog.Default(),
		ManagedMCPExtension: r.ManagedMCPExtension,
		WindowsGitBashPath:  activeGitBashPath,
	}
	run := r.RunWarmup
	if run == nil {
		run = native.WarmupPiPrefix
	}

	if err := ctx.Err(); err != nil {
		return false, err
	}
	// Clear any prior cached pin right before overwriting PolyStrata's RAM
	// pins so concurrent Runs cannot mix old pinned skills with new RAM state.
	r.PinnedSkills.ClearIfGen(target.PiModel, gen)

	// Both static prefixes share the initial step's deadline.
	ramCtx, ramCancel := context.WithTimeout(ctx, timeout)
	for _, item := range prepared {
		request := first.Bind(item.pinBase, bundle.Marker)
		if err := run(ramCtx, profile, workDir, item.instructionsPath, target.PiModel, first.Effort, request, mcpConfig); err != nil {
			ramCancel()
			return false, err
		}
	}
	ramErr := ramCtx.Err()
	ramCancel()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if ramErr != nil {
		return false, ramErr
	}
	// Commit immediately once RAM pins succeed so live Runs reuse the warmed
	// prefix while optional background SSD effort pins run, and cancellation
	// during disk effort warm-up never discards valid RAM pins.
	r.PinnedSkills.Commit(target.PiModel, gen, pinnedSkills)

	steps := make([]idlePrefixStep, 0, len(idle)*len(prepared)+1)
	for _, step := range idle {
		for _, item := range prepared {
			request := step.Bind(item.pinBase, bundle.Marker)
			steps = append(steps, idlePrefixStep{pinBase: item.pinBase, effort: step.Effort, run: func(stepCtx context.Context) error {
				return run(stepCtx, profile, workDir, item.instructionsPath, target.PiModel, step.Effort, request, mcpConfig)
			}})
		}
	}
	// Without an idle step the Kit offers no storage outside RAM, and voice
	// must not hold RAM while nobody is on a call.
	if voice := bundle.Voice; voice.valid() && len(idle) > 0 {
		instructionsPath := filepath.Join(workDir, "linger-voice.md")
		if err := os.WriteFile(instructionsPath, []byte(voice.Instructions), 0o600); err != nil {
			return false, fmt.Errorf("write voice prefix warm-up instructions: %w", err)
		}
		// The step only lends its storage and priority: Pi clamps the voice
		// effort to the model's levels exactly as it does for a call.
		request := idle[0].Bind("linger-voice", voice.Anchor)
		steps = append(steps, idlePrefixStep{pinBase: "linger-voice", effort: voice.Effort, run: func(stepCtx context.Context) error {
			_, err := r.runWithOptions()(stepCtx, profile, native.PiPrefixWarmupOptions{
				AllowEffortClamp: true, ToolFree: true, ScratchDir: workDir,
			}, instructionsPath, target.PiModel, voice.Effort, request, nil)
			return err
		}})
	}

	// Background steps yield to user leases before and during each step.
	idleWaitTimeout := r.DiskIdleWaitTimeout
	if idleWaitTimeout <= 0 {
		idleWaitTimeout = defaultDiskIdleWaitTimeout
	}
	for _, step := range steps {
		for attempt := 0; attempt <= maxDiskPinPreemptions; attempt++ {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			baseStepCtx := ctx
			var isPreempted func() bool
			var releaseIdle func()
			idleWaitCtx, idleWaitCancel := context.WithTimeout(ctx, idleWaitTimeout)
			if target.BeginIdleStep != nil {
				var idleErr error
				baseStepCtx, isPreempted, releaseIdle, idleErr = target.BeginIdleStep(ctx, idleWaitCtx)
				idleWaitCancel()
				if idleErr != nil {
					if ctx.Err() != nil {
						return false, ctx.Err()
					}
					slog.Warn("local_models.prefix_warmup_disk_idle_wait_timed_out",
						"model", target.ModelID,
						"pi_model", target.PiModel,
						"effort", step.effort,
						"prefix", step.pinBase,
						"error", idleErr,
					)
					break
				}
			} else {
				idleWaitCancel()
			}
			stepCtx, stepCancel := context.WithTimeout(baseStepCtx, timeout)
			stepErr := step.run(stepCtx)
			stepCancel()
			preemptedByLease := isPreempted != nil && isPreempted()
			if releaseIdle != nil {
				releaseIdle()
			}
			if stepErr == nil {
				break
			}
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			if preemptedByLease && attempt < maxDiskPinPreemptions {
				slog.Info("local_models.prefix_warmup_disk_effort_preempted",
					"model", target.ModelID,
					"pi_model", target.PiModel,
					"effort", step.effort,
					"prefix", step.pinBase,
					"attempt", attempt+1,
				)
				continue
			}
			slog.Warn("local_models.prefix_warmup_disk_effort_failed",
				"model", target.ModelID,
				"pi_model", target.PiModel,
				"effort", step.effort,
				"prefix", step.pinBase,
				"error", stepErr,
			)
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return true, nil
}

// WarmupRoomPrefix runs one detached Layer-2 cold-Room ephemeral prefill-only
// Pi turn matching the Room's resolved system prompt,
// working directory, skills directory, and managed MCP tool declarations.
func (r *PrefixWarmupRunner) WarmupRoomPrefix(ctx context.Context, req RoomPrefixWarmupRequest) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if strings.TrimSpace(r.ManagedMCPExtension) == "" ||
		strings.TrimSpace(req.Model) == "" ||
		strings.TrimSpace(req.WorkingDir) == "" ||
		strings.TrimSpace(req.SystemPrompt) == "" ||
		r.PiInstallation == nil {
		return 0, nil
	}
	install, ok := r.PiInstallation()
	if !ok || strings.TrimSpace(install.ExecutablePath) == "" {
		return 0, nil
	}
	activeGitBashPath := strings.TrimSpace(r.WindowsGitBashPath)
	if r.WindowsGitBashReport != nil {
		report := r.WindowsGitBashReport()
		if report == nil || !*report {
			activeGitBashPath = ""
		}
	}
	if r.TempBase != "" {
		if err := os.MkdirAll(r.TempBase, 0o700); err != nil {
			return 0, fmt.Errorf("create room prefix warm-up temp root: %w", err)
		}
	}
	scratchDir, err := os.MkdirTemp(r.TempBase, "room-prefix-warmup-*")
	if err != nil {
		return 0, fmt.Errorf("create room prefix warm-up directory: %w", err)
	}
	defer os.RemoveAll(scratchDir)

	instructionsPath := filepath.Join(scratchDir, "instructions.md")
	if err := os.WriteFile(instructionsPath, []byte(req.SystemPrompt), 0o600); err != nil {
		return 0, fmt.Errorf("write room prefix warm-up instructions: %w", err)
	}

	var mcpConfig json.RawMessage
	if r.WarmupMCPServers != nil {
		var closeMCP func()
		mcpConfig, closeMCP, err = r.WarmupMCPServers(ctx)
		if err != nil {
			return 0, err
		}
		if closeMCP != nil {
			defer closeMCP()
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	profile := native.Profile{
		Program:             install.ExecutablePath,
		Env:                 install.Environment,
		Logger:              slog.Default(),
		ManagedMCPExtension: r.ManagedMCPExtension,
		WindowsGitBashPath:  activeGitBashPath,
		LocalEngine:         req.Engine,
	}
	opts := native.PiPrefixWarmupOptions{
		AllowEffortClamp: true,
		ScratchDir:       scratchDir,
		WorkDir:          req.WorkingDir,
		SkillsDir:        req.SkillsDir,
	}
	return r.runWithOptions()(ctx, profile, opts, instructionsPath, req.Model, req.Effort, req.Request, mcpConfig)
}

// applyPinnedMinimalSkills embeds a model's warmed minimal <skills> block
// immediately before the static-prefix boundary of a Pi OperationSpec when the
// live context window uses the minimal skill index and every pinned (Name,
// Hint) entry matches the Run's workspace byte for byte. Any extra workspace
// skills are appended at the tail in <additional-skills>.
func (d *Daemon) applyPinnedMinimalSkills(spec *provider.OperationSpec) {
	if d == nil || d.pinnedMinimalSkills == nil || spec == nil || spec.Provider != "pi" || spec.SkillsIndexed {
		return
	}
	if spec.StaticPrefixBytes <= 0 || spec.StaticPrefixBytes > len(spec.SystemPrompt) {
		return
	}
	if !native.UsesMinimalSkillIndexForModel(spec.Model, spec.DefaultModel, spec.ContextWindow, d.executor.DisableMicroPrefix) {
		return
	}
	effectiveModel := resolveEffectivePiModel(spec.Model, spec.DefaultModel)
	pinned := d.pinnedMinimalSkills.Get(effectiveModel)
	prefixBlock, extraBlock, matched := native.SplitPinnedPiMinimalSkills(spec.WorkingDirectory, pinned)
	if !matched {
		return
	}
	staticPrefix := spec.SystemPrompt[:spec.StaticPrefixBytes]
	tail := spec.SystemPrompt[spec.StaticPrefixBytes:]
	if tail != "" && !strings.HasPrefix(tail, "\n\n") {
		return
	}
	rest := strings.TrimPrefix(tail, "\n\n")
	parts := make([]string, 0, 4)
	parts = append(parts, staticPrefix, prefixBlock)
	if strings.TrimSpace(rest) != "" {
		parts = append(parts, rest)
	}
	if strings.TrimSpace(extraBlock) != "" {
		parts = append(parts, extraBlock)
	}
	spec.SystemPrompt = strings.Join(parts, "\n\n")
	spec.StaticPrefixBytes = len(staticPrefix) + len("\n\n") + len(prefixBlock)
	spec.SkillsIndexed = true
}

// reuseOrApplyPinnedMinimalSkills reuses the pre-admission pinned-skill result
// computed on prepared when all skill-selection inputs are unchanged, avoiding
// a second .agents/skills filesystem walk under admissionMu.
func (d *Daemon) reuseOrApplyPinnedMinimalSkills(
	spec *provider.OperationSpec,
	prepared provider.OperationSpec,
	prePinnedSystemPrompt string,
	prePinnedStaticPrefixBytes int,
) {
	if spec == nil {
		return
	}
	if spec.Provider == prepared.Provider &&
		spec.Model == prepared.Model &&
		spec.DefaultModel == prepared.DefaultModel &&
		spec.ContextWindow == prepared.ContextWindow &&
		spec.WorkingDirectory == prepared.WorkingDirectory &&
		spec.SystemPrompt == prePinnedSystemPrompt &&
		spec.StaticPrefixBytes == prePinnedStaticPrefixBytes {
		spec.SystemPrompt = prepared.SystemPrompt
		spec.StaticPrefixBytes = prepared.StaticPrefixBytes
		spec.SkillsIndexed = prepared.SkillsIndexed
		return
	}
	d.applyPinnedMinimalSkills(spec)
}

func (v *staticVoicePrefix) valid() bool {
	return v != nil && strings.TrimSpace(v.Anchor) != "" && strings.Contains(v.Instructions, v.Anchor)
}

func (r *PrefixWarmupRunner) runWithOptions() func(context.Context, native.Profile, native.PiPrefixWarmupOptions, string, string, string, native.PiWarmupRequest, json.RawMessage) (int, error) {
	if r.RunWarmupWithOptions != nil {
		return r.RunWarmupWithOptions
	}
	return native.WarmupPiPrefixWithResult
}

func (r *PrefixWarmupRunner) httpClient() *http.Client {
	if r.HTTPClient != nil {
		return r.HTTPClient
	}
	return defaultPrefixFetchClient
}

func (r *PrefixWarmupRunner) staticPrefixes(ctx context.Context, contentURL string, windowsGitBash *bool) (staticPrefixBundle, bool, error) {
	reqCtx, cancel := context.WithTimeout(ctx, defaultPrefixFetchTimeout)
	defer cancel()
	endpoint := contentURL + "/static-prefixes/v1"
	if windowsGitBash != nil {
		if *windowsGitBash {
			endpoint += "?windows_git_bash=1"
		} else {
			endpoint += "?windows_git_bash=0"
		}
	}
	request, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return staticPrefixBundle{}, false, err
	}
	request.Header.Set("Cache-Control", "no-store")
	response, err := r.httpClient().Do(request)
	if err != nil {
		return staticPrefixBundle{}, false, fmt.Errorf("fetch static prefixes: %w", err)
	}
	defer response.Body.Close()

	if response.StatusCode == http.StatusNotFound {
		return staticPrefixBundle{}, false, nil
	}
	if response.StatusCode != http.StatusOK {
		return staticPrefixBundle{}, false, fmt.Errorf("fetch static prefixes: unexpected HTTP %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxStaticPrefixBundleBytes+1))
	if err != nil {
		return staticPrefixBundle{}, false, fmt.Errorf("read static prefixes: %w", err)
	}
	if len(body) > maxStaticPrefixBundleBytes {
		return staticPrefixBundle{}, false, fmt.Errorf("static prefixes exceeded %d bytes", maxStaticPrefixBundleBytes)
	}
	var bundle staticPrefixBundle
	if err := json.Unmarshal(body, &bundle); err != nil {
		return staticPrefixBundle{}, false, fmt.Errorf("decode static prefixes: %w", err)
	}
	if bundle.Version != 1 {
		return staticPrefixBundle{}, false, fmt.Errorf("unsupported static prefixes version %d", bundle.Version)
	}
	if bundle.CompactMaxContextTokens <= 0 {
		return staticPrefixBundle{}, false, fmt.Errorf("static prefixes compact_max_context_tokens must be positive, got %d", bundle.CompactMaxContextTokens)
	}
	if strings.TrimSpace(bundle.Marker) == "" {
		return staticPrefixBundle{}, false, fmt.Errorf("static prefixes marker is empty")
	}
	return bundle, true, nil
}
