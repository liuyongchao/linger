package native

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/platform/privatefs"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/process"
	localworkspace "github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/workspace"
)

type freehandRuntime struct{ profile Profile }

type freehandTurn struct {
	ctx       context.Context
	events    chan Event
	mu        sync.Mutex
	session   string
	live      bool
	output    strings.Builder
	tools     map[string]string
	completed map[string]bool
	progress  chan struct{}
}

func (r *freehandRuntime) Start(ctx context.Context, prompt string, spec RunSpec) (*Run, error) {
	if runtime.GOOS == "windows" {
		return nil, errors.New("FreeHand is not supported on Windows")
	}
	if spec.PrepareOnly {
		return nil, ErrProviderPrepareNotEligible
	}
	if spec.AssignSessionID != "" || len(spec.ComputerArgs) != 0 || len(spec.AgentArgs) != 0 || spec.Effort != "" {
		return nil, errors.New("FreeHand does not support custom arguments, assigned sessions or reasoning controls")
	}
	if !filepath.IsAbs(spec.Dir) || !filepath.IsAbs(spec.RuntimeHome) || !filepath.IsAbs(r.profile.Env["FREEHAND_HOME"]) {
		return nil, errors.New("FreeHand requires a managed account, scope home and absolute workspace")
	}
	dir, err := filepath.EvalSymlinks(spec.Dir)
	if err != nil {
		return nil, err
	}
	spec.Dir = dir
	if strings.TrimSpace(prompt) == "" {
		return nil, errors.New("FreeHand requires a non-empty prompt")
	}
	if spec.ShellTextHook == "" {
		return nil, errors.New("FreeHand requires the Computer permission hook executable")
	}
	servers, err := acpMCPServers(mcpNamespace(spec.MCPServers))
	if err != nil {
		return nil, err
	}
	for _, raw := range servers {
		server := raw.(map[string]any)
		if kind, _ := server["type"].(string); kind != "" && kind != "http" {
			return nil, errors.New("FreeHand supports only stdio and HTTP MCP servers")
		}
	}
	if err := localworkspace.ConfigureFreeHandProject(r.profile.Env["FREEHAND_HOME"], spec.Dir, freehandHookCommand(spec.ShellTextHook)); err != nil {
		return nil, err
	}
	static := freehandInstructions(spec)
	digest, err := freehandConfiguration(r.profile.Env["FREEHAND_HOME"], spec.Model, static, r.profile.ResidentSkillDigest)
	if err != nil {
		return nil, err
	}
	if spec.ResumeID != "" {
		binding, loadErr := localworkspace.LoadFreeHandSession(spec.RuntimeHome, spec.ResumeID)
		if loadErr != nil || binding.Directory != spec.Dir || binding.Configuration != digest {
			if spec.ResumeRequired {
				return nil, ErrSessionNotFound
			}
			spec.ResumeID = ""
		}
	}
	runCtx, cancel := budgetContext(ctx, spec.Budget)
	events := make(chan Event, 256)
	outcome := make(chan Outcome, 1)
	turn := &freehandTurn{ctx: runCtx, events: events, tools: map[string]string{}, completed: map[string]bool{}, progress: make(chan struct{}, 1)}
	go func() {
		defer cancel()
		defer close(outcome)
		defer close(events)
		started := time.Now()
		result := r.execute(runCtx, prompt, static, digest, spec, servers, turn)
		result.ElapsedMs = time.Since(started).Milliseconds()
		outcome <- result
	}()
	return &Run{Events: events, Outcome: outcome}, nil
}

func freehandInstructions(spec RunSpec) string {
	parts := []string{}
	for _, value := range []*string{&spec.SystemPrompt, spec.BaseInstructions, spec.DeveloperInstructions} {
		if value != nil && strings.TrimSpace(*value) != "" {
			parts = append(parts, *value)
		}
	}
	return strings.Join(parts, "\n\n")
}

func freehandConfiguration(home, model, instructions, skills string) (string, error) {
	data, err := privatefs.ReadFile(filepath.Join(home, "config.json"), 1<<20)
	if err != nil {
		return "", err
	}
	var config map[string]any
	if json.Unmarshal(data, &config) != nil {
		return "", errors.New("FreeHand configuration is invalid")
	}
	delete(config, "projects")
	delete(config, "hooks")
	encoded, err := json.Marshal([]any{config, model, instructions, skills})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

func (r *freehandRuntime) execute(ctx context.Context, prompt, static, digest string, spec RunSpec, servers []any, turn *freehandTurn) (result Outcome) {
	result = Outcome{Status: statusFailed}
	fail := func(err error) Outcome {
		result.Error = "FreeHand operation failed"
		if errors.Is(err, ErrSessionNotFound) {
			result.Error = "FreeHand session is unavailable"
			result.ResumeRefused = true
		}
		if status := interruptedStatus(ctx); status != "" {
			result.Status = status
		}
		return result
	}
	hook, err := newFreehandHook(ctx, spec)
	if err != nil {
		return fail(err)
	}
	defer hook.close()
	env := make(map[string]string, len(r.profile.Env)+1)
	for key, value := range r.profile.Env {
		env[key] = value
	}
	env["LINGER_FREEHAND_HOOK"] = hook.path
	args := []string{}
	if spec.Model != "" && spec.Model != "freehand-default" {
		args = append(args, "--model", spec.Model)
	}
	args = append(args, "acp")
	program := r.profile.Program
	if program == "" {
		program = "freehand"
	}
	procCtx, stop := context.WithCancel(context.Background())
	defer stop()
	cmd := ownedCommand(procCtx, profileInvocation(program, nil, env), args...)
	cmd.Dir, cmd.WaitDelay = spec.Dir, time.Second
	stdinRead, stdin, err := os.Pipe()
	if err != nil {
		return fail(err)
	}
	stdout, stdoutWrite, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdinRead.Close()
		return fail(err)
	}
	defer stdinRead.Close()
	defer stdoutWrite.Close()
	cmd.Stdin, cmd.Stdout = stdinRead, stdoutWrite
	var release func() error
	if r.profile.RetainProcessTemp != nil {
		release, err = r.profile.RetainProcessTemp()
		if err != nil {
			_ = stdin.Close()
			_ = stdout.Close()
			return fail(err)
		}
	}
	if err = process.Start(cmd); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		if release != nil {
			_ = release()
		}
		return fail(err)
	}
	_ = stdinRead.Close()
	_ = stdoutWrite.Close()
	spec.Readiness.spawned()
	logRuntimeLaunch(r.profile.Logger, "freehand", "acp", cmd)
	exited := make(chan struct{})
	var exitError error
	go func() { exitError = cmd.Wait(); close(exited) }()
	var forcedStop atomic.Bool
	killOwned := func() {
		if !process.WaitEmpty(cmd, 0) {
			forcedStop.Store(true)
			_ = process.Signal(cmd, syscall.SIGKILL)
		}
	}
	stopCancellationWatch := context.AfterFunc(ctx, func() {
		select {
		case <-exited:
		case <-time.After(3 * time.Second):
		}
		_ = stdin.Close()
		killOwned()
	})
	defer stopCancellationWatch()
	conn := newACPConn(stdin, turn.handle)
	conn.frameLimit, conn.strict = 16<<20, true
	go conn.serve(stdout)
	promptSettled := true
	promptAttempted := false
	defer func() {
		turn.mu.Lock()
		turn.live = false
		result.Output = turn.output.String()
		turn.mu.Unlock()
		_ = stdin.Close()
		select {
		case <-exited:
		case <-time.After(3 * time.Second):
		}
		killOwned()
		processExited := false
		select {
		case <-exited:
			processExited = true
		case <-time.After(3 * time.Second):
		}
		_ = stdout.Close()
		<-conn.closed
		gracefulExit := processExited && exitError == nil && !forcedStop.Load()
		result.ExitConfirmed = process.WaitEmpty(cmd, 3*time.Second) && promptSettled && (!promptAttempted || gracefulExit)
		result.ExitUnconfirmed = !result.ExitConfirmed
		if result.ExitConfirmed {
			process.Release(cmd)
			if release != nil {
				_ = release()
			}
		}
	}()
	startup := spec.StartupBudget
	if startup <= 0 {
		startup = 30 * time.Second
	}
	startCtx, startCancel := context.WithTimeout(ctx, startup)
	defer startCancel()
	stopStartupWatch := context.AfterFunc(startCtx, func() {
		_ = stdin.Close()
		killOwned()
	})
	defer stopStartupWatch()
	raw, err := conn.call(startCtx, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{"fs": map[string]any{"readTextFile": false, "writeTextFile": false}, "terminal": false}, "clientInfo": map[string]any{"name": "linger-computer", "version": r.profile.ComputerVersion}})
	if err != nil {
		return fail(err)
	}
	var init struct {
		ProtocolVersion int `json:"protocolVersion"`
		Capabilities    struct {
			LoadSession bool `json:"loadSession"`
			MCP         struct {
				HTTP bool `json:"http"`
			} `json:"mcpCapabilities"`
		} `json:"agentCapabilities"`
	}
	if json.Unmarshal(raw, &init) != nil || init.ProtocolVersion != 1 || (spec.ResumeID != "" && !init.Capabilities.LoadSession) {
		return fail(errors.New("FreeHand ACP capabilities are incompatible"))
	}
	for _, server := range servers {
		if server.(map[string]any)["type"] == "http" && !init.Capabilities.MCP.HTTP {
			return fail(errors.New("FreeHand does not support HTTP MCP"))
		}
	}
	params := map[string]any{"cwd": spec.Dir, "mcpServers": servers}
	method := "session/new"
	if spec.ResumeID != "" {
		method = "session/load"
		params["sessionId"] = spec.ResumeID
	}
	raw, err = conn.call(startCtx, method, params)
	if err != nil {
		if spec.ResumeID != "" {
			return fail(ErrSessionNotFound)
		}
		return fail(err)
	}
	stopStartupWatch()
	if err := startCtx.Err(); err != nil {
		return fail(err)
	}
	session := spec.ResumeID
	if session == "" {
		var created struct {
			ID string `json:"sessionId"`
		}
		if json.Unmarshal(raw, &created) != nil || created.ID == "" {
			return fail(errors.New("FreeHand returned no session"))
		}
		session = created.ID
	}
	if err := localworkspace.SaveFreeHandSession(spec.RuntimeHome, localworkspace.FreeHandSession{ID: session, Directory: spec.Dir, Configuration: digest}); err != nil {
		return fail(err)
	}
	result.SessionID = session
	spec.Readiness.session(spec.ResumeID != "")
	hook.bind(session)
	turn.mu.Lock()
	turn.session = session
	turn.live = true
	turn.mu.Unlock()
	if spec.MCPReady != nil {
		if err = spec.MCPReady(ctx); err != nil {
			return fail(err)
		}
	}
	turn.emit(Event{Kind: EventStatus, SessionID: session, TurnID: session, SentAt: time.Now()})
	if spec.ResumeID == "" && static != "" {
		prompt = "<linger_context>\n" + static + "\n</linger_context>\n\n" + prompt
	}
	for attempt := 0; ; attempt++ {
		turn.emit(Event{Kind: EventAwaitingModel})
		promptSettled = false
		promptAttempted = true
		reply, releaseReply, err := conn.sendRequest("session/prompt", map[string]any{"sessionId": session, "prompt": []any{map[string]any{"type": "text", "text": prompt}}})
		if err != nil {
			return fail(err)
		}
		raw, err = turn.awaitPrompt(ctx, conn, session, reply, spec)
		releaseReply()
		var settled struct {
			Reason string `json:"stopReason"`
		}
		if json.Unmarshal(raw, &settled) == nil {
			switch settled.Reason {
			case "cancelled", "end_turn", "refusal", "max_turn_requests", "max_tokens":
				promptSettled = true
			}
		}
		var rpcError *acpError
		if errors.As(err, &rpcError) {
			promptSettled = true
		}
		if ctx.Err() != nil {
			return fail(ctx.Err())
		}
		if errors.Is(err, context.DeadlineExceeded) {
			result.Status = statusTimeout
		}
		if err != nil {
			return fail(err)
		}
		if !promptSettled {
			return fail(errors.New("invalid FreeHand prompt response"))
		}
		if settled.Reason == "cancelled" {
			result.Status = statusAborted
			return result
		}
		if spec.StopHook != nil && attempt < maxStopHookBlocks {
			decision := spec.StopHook(ctx, StopHookRequest{Runtime: "freehand", StopHookActive: attempt > 0})
			if decision.Action == "block" && decision.Reason != "" {
				prompt = decision.Reason
				continue
			}
		}
		result.Status = statusCompleted
		return result
	}
}

func (t *freehandTurn) emit(event Event) {
	event.ObservedAt = time.Now()
	select {
	case t.events <- event:
	case <-t.ctx.Done():
	}
}

func (t *freehandTurn) handle(frame acpFrame) {
	if frame.Method != "session/update" {
		return
	}
	var notification struct {
		Session string `json:"sessionId"`
		Update  struct {
			Type    string          `json:"sessionUpdate"`
			Content json.RawMessage `json:"content"`
			ID      string          `json:"toolCallId"`
			Kind    string          `json:"kind"`
			Title   string          `json:"title"`
			Status  string          `json:"status"`
			Input   map[string]any  `json:"rawInput"`
		} `json:"update"`
	}
	if json.Unmarshal(frame.Params, &notification) != nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.live || notification.Session != t.session {
		return
	}
	u := notification.Update
	if u.Type == "agent_message_chunk" || u.Type == "agent_thought_chunk" || u.Type == "tool_call" || u.Type == "tool_call_update" {
		select {
		case t.progress <- struct{}{}:
		default:
		}
	}
	switch u.Type {
	case "agent_message_chunk", "agent_thought_chunk":
		var content struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(u.Content, &content) != nil || content.Type != "text" {
			return
		}
		kind := EventReasoning
		if u.Type == "agent_message_chunk" {
			kind = EventText
			t.output.WriteString(content.Text)
		}
		t.emit(Event{Kind: kind, Body: content.Text, StreamingText: kind == EventText})
	case "tool_call":
		if u.ID == "" {
			return
		}
		if _, exists := t.tools[u.ID]; exists {
			return
		}
		t.tools[u.ID] = ""
		name := u.Title
		if u.Kind == "execute" {
			name = "Bash"
		}
		t.emit(Event{Kind: EventToolCall, ID: u.ID, ToolName: name, Input: u.Input, ActivityTitle: u.Title})
	case "tool_call_update":
		previous, exists := t.tools[u.ID]
		if !exists || t.completed[u.ID] {
			return
		}
		var blocks []struct {
			Content struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if json.Unmarshal(u.Content, &blocks) != nil {
			return
		}
		var text strings.Builder
		for _, block := range blocks {
			if block.Content.Type == "text" {
				text.WriteString(block.Content.Text)
			}
		}
		current := text.String()
		if u.Status == "completed" || u.Status == "failed" {
			t.completed[u.ID] = true
			t.emit(Event{Kind: EventToolOutput, ID: u.ID, Output: current, IsError: u.Status == "failed"})
		} else if current != previous {
			delta := strings.TrimPrefix(current, previous)
			t.emit(Event{Kind: EventToolProgress, ID: u.ID, Output: delta})
		}
		t.tools[u.ID] = current
	}
}

func (t *freehandTurn) awaitPrompt(ctx context.Context, conn *acpConn, session string, reply <-chan acpFrame, spec RunSpec) (json.RawMessage, error) {
	first, silence := spec.FirstProgressBudget, spec.SilenceBudget
	if first <= 0 {
		first = time.Minute
	}
	if silence <= 0 {
		silence = 10 * time.Minute
	}
	timer := time.NewTimer(first)
	defer timer.Stop()
	var interruption error
	for interruption == nil {
		select {
		case frame := <-reply:
			if frame.Error != nil {
				return nil, frame.Error
			}
			return frame.Result, nil
		case <-conn.closed:
			select {
			case frame := <-reply:
				if frame.Error == nil {
					return frame.Result, nil
				}
				return frame.Result, frame.Error
			default:
			}
			return nil, errACPClosed
		case <-ctx.Done():
			interruption = ctx.Err()
		case <-timer.C:
			interruption = context.DeadlineExceeded
		case <-t.progress:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(silence)
		}
	}
	sent := make(chan struct{})
	go func() { _ = conn.notify("session/cancel", map[string]any{"sessionId": session}); close(sent) }()
	select {
	case <-sent:
	case <-time.After(time.Second):
	}
	select {
	case frame := <-reply:
		if frame.Error == nil {
			return frame.Result, interruption
		}
		return nil, errors.Join(interruption, frame.Error)
	case <-conn.closed:
		select {
		case frame := <-reply:
			if frame.Error == nil {
				return frame.Result, interruption
			}
			return frame.Result, errors.Join(interruption, frame.Error)
		default:
		}
	case <-time.After(3 * time.Second):
	}
	return nil, interruption
}
