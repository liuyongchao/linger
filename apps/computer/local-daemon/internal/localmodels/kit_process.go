package localmodels

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/kitpolicy"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/process"
	wire "github.com/simplexai-labs/linger/contracts-go/runnergateway"
)

func (t *Tool) hasModule(name string) bool {
	if t == nil || t.ModuleDirectory == "" {
		return false
	}
	info, err := os.Lstat(filepath.Join(t.ModuleDirectory, "localmodels", name))
	return err == nil && info.Mode().IsRegular()
}

// Select the transport from the installed Kit, never from a failed request.
func (t *Tool) hasModelServer() bool { return t.hasModule("model_server.py") }

// Only a pre-HTTP installation returns (nil, nil). A failed handshake or
// request must never reroute a capability check through a different Kit.
func (l *Library) modelClient(ctx context.Context, tool *Tool, gen uint64) (*KitClient, error) {
	if !tool.hasModelServer() {
		if tool.ownsLifecycle() || tool.hasManagement() {
			return nil, errors.New("managed Kit is missing its model server")
		}
		return nil, nil
	}
	select {
	case l.kitGate <- struct{}{}:
		defer func() { <-l.kitGate }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	child := l.prepareKitProcess(ctx, tool, gen)
	if child == nil {
		return nil, errors.New("Kit model server unavailable")
	}
	return child.client, nil
}

// Protect the supervised process through the last response chunk, even if
// another goroutine unloads the last chat model.
func (l *Library) holdKit() func() {
	if l == nil {
		return func() {}
	}
	l.mu.Lock()
	l.activeKitCalls++
	l.mu.Unlock()
	return func() {
		l.mu.Lock()
		l.activeKitCalls--
		if l.activeKitCalls == 0 && l.kitStopDeferred {
			l.syncKitProcessLocked()
		}
		l.mu.Unlock()
	}
}

// Coalesce changes while a child starts. Read the latest load
// state after acquiring the gate so a stop or swap cannot be dropped.
func (l *Library) syncKitProcessLocked() {
	if l.closed || l.kitSyncPending || l.kitGate == nil {
		return
	}
	l.kitSyncPending = true
	l.wg.Go(func() {
		// Never close a just-started server in the middle of a status read.
		l.refreshMu.Lock()
		defer l.refreshMu.Unlock()
		l.kitGate <- struct{}{}
		defer func() { <-l.kitGate }()
		tool, gen := l.toolHandle.Snapshot()
		// Re-read selection after a source switch. Standby may keep an
		// existing server, but a refresh after explicit stop cannot start one.
		standby := l.kitProcess != nil && tool.ownsLifecycle() && ReadOverlay(tool.StateDirectory).UsesLocalKit()
		l.mu.Lock()
		l.kitSyncPending = false
		loaded := !l.closed && l.stoppingCount == 0 && (standby || len(l.piInstances) > 0 || len(l.probes) > 0)
		l.kitStopDeferred = !loaded && !l.closed && l.activeKitCalls > 0
		deferStop := l.kitStopDeferred
		l.mu.Unlock()
		if deferStop {
			return
		}
		if loaded && tool.hasModelServer() {
			l.prepareKitProcess(l.ctx, tool, gen)
		} else {
			l.stopKitProcess()
		}
	})
}

// One supervised process serves the Library. The pipe carries only its handshake.
type kitProcess struct {
	client     *KitClient
	generation uint64
	cmd        *exec.Cmd
	input      io.WriteCloser
	pipe       *os.File
	done       chan struct{}
}

func (r *kitProcess) kill() { _ = r.cmd.Process.Kill() }

func (l *Library) stopKitProcess() {
	if r := l.kitProcess; r != nil {
		l.kitProcess = nil
		r.stop()
	}
}

func (r *kitProcess) stop() {
	if r.client != nil {
		r.client.Close()
	}
	_ = r.input.Close()
	_ = r.pipe.Close()
	select {
	case <-r.done:
	case <-time.After(time.Second):
		r.kill()
		<-r.done
	}
}

// Called with kitGate held. A Kit swap invalidates even a reader whose
// interpreter and module paths are unchanged.
func (l *Library) prepareKitProcess(ctx context.Context, tool *Tool, gen uint64) *kitProcess {
	l.mu.Lock()
	unavailable := l.closed || l.stoppingCount > 0
	l.mu.Unlock()
	if unavailable || ctx.Err() != nil {
		return nil
	}
	if active, current := l.toolHandle.Snapshot(); ctx.Err() != nil || l.ctx.Err() != nil || gen != current || active == nil || tool == nil || *active != *tool {
		return nil
	}
	if r := l.kitProcess; r != nil {
		select {
		case <-r.done:
		default:
			if gen == r.generation && r.client != nil {
				return r
			}
		}
		l.stopKitProcess()
	}
	if tool == nil || tool.Python == "" || tool.StateDirectory == "" || tool.ModuleDirectory == "" {
		return nil
	}
	cmd := tool.commandArgs(l.environment, []string{"-P", "-s", "-S", "-m", "localmodels.model_server", "--parent", "--base-dir", tool.BaseDirectory})
	input, err := cmd.StdinPipe()
	if err != nil {
		return nil
	}
	// Own the read end so Wait can reap a failed reader even while idle.
	pipe, out, err := os.Pipe()
	if err != nil {
		_ = input.Close()
		return nil
	}
	diagnostics := &process.TailWriter{Limit: 4096}
	detail := func() string { return clipTail(redactSetupText(diagnostics.String()), 320) }
	cmd.Stderr = diagnostics
	cmd.WaitDelay = time.Second
	cmd.Stdout = out
	err = cmd.Start()
	_ = out.Close()
	if err != nil {
		slog.Warn("local_models.kit_start_failed", "error", err)
		_ = pipe.Close()
		return nil
	}
	r := &kitProcess{
		generation: gen, cmd: cmd, input: input, pipe: pipe,
		done: make(chan struct{}),
	}
	l.kitProcess = r
	go func() {
		if err := cmd.Wait(); err != nil && l.ctx.Err() == nil {
			slog.Warn("local_models.kit_exit", "exit_code", cmd.ProcessState.ExitCode(), "detail", detail())
		}
		close(r.done)
	}()
	ready, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	stop := context.AfterFunc(ready, r.kill)
	line, err := bufio.NewReaderSize(pipe, 4096).ReadSlice('\n')
	var info struct {
		Schema, Token         string
		Management            string `json:"management_token"`
		PrivateStatus         bool   `json:"private_status"`
		Chat, Audio, Capacity bool
		Port                  int
	}
	if !stop() || ready.Err() != nil || err != nil || json.Unmarshal(line, &info) != nil || info.Schema != "localmodels.model-server/v1" || info.Port < 1 || info.Port > 65535 {
		l.stopKitProcess()
		if ctx.Err() == nil {
			slog.Warn("local_models.kit_start_failed", "stage", "handshake", "timeout", ready.Err() != nil, "detail", detail())
		}
		return nil
	}
	r.client, err = NewKitClient(fmt.Sprintf("http://127.0.0.1:%d", info.Port), info.Token)
	if err != nil {
		l.stopKitProcess()
		return nil
	}
	if tool.hasManagement() {
		if !kitToken.MatchString(info.Management) || info.Management == info.Token {
			slog.Warn("local_models.kit_start_failed", "stage", "management_auth")
			l.stopKitProcess()
			return nil
		}
		r.client.management = info.Management
		r.client.privateStatus = info.PrivateStatus
		r.client.region = func() string { return tool.downloadRegion(l.environment) }
	}
	r.client.chat, r.client.audio, r.client.capacity, r.client.done = info.Chat, info.Audio, info.Capacity, r.done
	return r
}

// verifyKitCandidate runs the installed transport in isolation. It cannot
// retire the working child or publish transient credentials into Pi.
func verifyKitCandidate(ctx context.Context, tool *Tool, env map[string]string, policy *kitpolicy.Policy, now time.Time) (wire.LocalModelsSnapshot, []DirectPiModelSpec, error) {
	candidate := New(Options{Tool: tool, Environment: env, IdleUnloadTTL: -1})
	defer candidate.Close()
	raw, code, err := candidate.libraryStatus(ctx, tool, candidate.toolHandle.Generation())
	if err != nil {
		return wire.LocalModelsSnapshot{}, nil, err
	}
	if code != 0 {
		return wire.LocalModelsSnapshot{}, nil, fmt.Errorf("post-swap live status exited %d", code)
	}
	snapshot, parsed, err := mapStatusWithPolicy(raw, now, policy)
	if err != nil {
		return snapshot, nil, err
	}
	// Only this goroutine uses the private candidate, with no idle sweeper.
	if child := candidate.kitProcess; child != nil && child.client != nil && child.client.chat {
		specs := specsFromSnapshot(tool.StateDirectory, snapshot, parsed)
		bound, err := child.client.bindChat(slices.Clone(specs), nil)
		if err != nil {
			return snapshot, nil, err
		}
		if !child.client.offersChat(ctx, bound...) {
			return snapshot, nil, errors.New("candidate Kit does not serve a loaded model")
		}
	}
	return snapshot, parsed, nil
}
