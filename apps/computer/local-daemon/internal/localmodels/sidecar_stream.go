package localmodels

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/process"
	wire "github.com/simplexai-labs/linger/contracts-go/runnergateway"
)

// speechEventLine is one localmodels.speech-event/v1 or localmodels.tts-event/v1
// JSONL event line (or terminal JSON document).
type speechEventLine struct {
	Schema         string          `json:"schema"`
	Event          string          `json:"event"`
	Model          json.RawMessage `json:"model"`
	Step           string          `json:"step"`
	DoneBytes      float64         `json:"done_bytes"`
	TotalBytes     float64         `json:"total_bytes"`
	BytesPerSecond float64         `json:"bytes_per_second"`
	Source         string          `json:"source"`
	Connections    *float64        `json:"connections"`
	Code           string          `json:"code"`
	Message        string          `json:"message"`
}

func (e speechEventLine) modelID(fallback string) string {
	var id string
	if json.Unmarshal(e.Model, &id) == nil && id != "" {
		return id
	}
	var obj struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(e.Model, &obj) == nil && obj.ID != "" {
		return obj.ID
	}
	return fallback
}

func parseSidecarEvent(line []byte, expectedSchema string) (speechEventLine, bool) {
	if len(line) == 0 {
		return speechEventLine{}, false
	}
	var ev speechEventLine
	if err := json.Unmarshal(line, &ev); err != nil || ev.Schema != expectedSchema {
		return speechEventLine{}, false
	}
	switch ev.Event {
	case "progress", "result", "error":
		return ev, true
	default:
		return speechEventLine{}, false
	}
}

func buildSidecarDownloadProgress(step string, ev speechEventLine) *wire.LocalSpeechDownloadProgress {
	return &wire.LocalSpeechDownloadProgress{
		Step:           step,
		DoneBytes:      bytesValue(ev.DoneBytes),
		TotalBytes:     bytesValue(ev.TotalBytes),
		BytesPerSecond: bytesValue(ev.BytesPerSecond),
		Source:         clip(strings.TrimSpace(ev.Source), 200),
		Connections:    counter(ev.Connections),
	}
}

func cloneJSON[T any](value T) T {
	encoded, err := json.Marshal(value)
	if err != nil {
		return value
	}
	var clone T
	if json.Unmarshal(encoded, &clone) != nil {
		return value
	}
	return clone
}

// sidecarProgressPublisher coordinates deep-cloned snapshot commits and
// throttled JSONL progress updates for SpeechLibrary and TtsLibrary.
type sidecarProgressPublisher[S any] struct {
	publishMu sync.Mutex

	lastProgress time.Time
	timer        *time.Timer
	timerID      uint64
	commits      uint64
}

func (p *sidecarProgressPublisher[S]) stopTimerLocked() {
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
		p.timerID++
	}
}

func (p *sidecarProgressPublisher[S]) waitPendingPublish() {
	p.publishMu.Lock()
	p.publishMu.Unlock() //nolint:staticcheck // SA2001: barrier lock waits for any in-flight publish callback to finish
}

func (p *sidecarProgressPublisher[S]) commitAndPublish(
	mu *sync.Mutex,
	closed *bool,
	current **S,
	publish func(S),
	snapshot S,
	onCommit func(),
) {
	p.publishMu.Lock()
	defer p.publishMu.Unlock()
	mu.Lock()
	if *closed {
		mu.Unlock()
		return
	}
	p.stopTimerLocked()
	stored := cloneJSON(snapshot)
	*current = &stored
	p.commits++
	if onCommit != nil {
		onCommit()
	}
	mu.Unlock()
	publish(cloneJSON(stored))
}

func (p *sidecarProgressPublisher[S]) publishIfUnchanged(
	mu *sync.Mutex,
	closed *bool,
	publish func(S),
	snapshot S,
	expectedCommits uint64,
) bool {
	p.publishMu.Lock()
	defer p.publishMu.Unlock()
	mu.Lock()
	if *closed {
		mu.Unlock()
		return false
	}
	newerCommitted := p.commits != expectedCommits
	mu.Unlock()
	if newerCommitted {
		return true
	}
	publish(snapshot)
	return true
}

type sidecarUpdateStatus int

const (
	sidecarUpdateRejected sidecarUpdateStatus = iota
	sidecarUpdateCommitted
	sidecarUpdateStale
)

func (p *sidecarProgressPublisher[S]) commitAndPublishIf(
	mu *sync.Mutex,
	closed *bool,
	current **S,
	publish func(S),
	snapshot S,
	allowLocked func() bool,
	prepareLocked func(prev *S, next *S),
	onCommit func(),
) (S, bool) {
	p.publishMu.Lock()
	defer p.publishMu.Unlock()
	mu.Lock()
	if *closed {
		mu.Unlock()
		return snapshot, false
	}
	if allowLocked != nil && !allowLocked() {
		var existing S
		if *current != nil {
			existing = cloneJSON(**current)
		}
		mu.Unlock()
		return existing, false
	}
	p.stopTimerLocked()
	stored := cloneJSON(snapshot)
	if prepareLocked != nil {
		prepareLocked(*current, &stored)
	}
	*current = &stored
	p.commits++
	if onCommit != nil {
		onCommit()
	}
	published := cloneJSON(stored)
	mu.Unlock()
	publish(published)
	return cloneJSON(published), true
}

func (p *sidecarProgressPublisher[S]) updateAndPublish(
	mu *sync.Mutex,
	closed *bool,
	current **S,
	publish func(S),
	allowLocked func(commits uint64) bool,
	mutate func(*S) bool,
	onCommit func(S),
) (S, sidecarUpdateStatus) {
	var zero S
	p.publishMu.Lock()
	defer p.publishMu.Unlock()
	mu.Lock()
	if *closed || *current == nil {
		mu.Unlock()
		return zero, sidecarUpdateRejected
	}
	if allowLocked != nil && !allowLocked(p.commits) {
		existing := cloneJSON(**current)
		mu.Unlock()
		return existing, sidecarUpdateStale
	}
	next := cloneJSON(**current)
	if !mutate(&next) {
		mu.Unlock()
		return zero, sidecarUpdateRejected
	}
	p.stopTimerLocked()
	*current = &next
	p.commits++
	if onCommit != nil {
		onCommit(next)
	}
	published := cloneJSON(next)
	mu.Unlock()
	publish(published)
	return cloneJSON(published), sidecarUpdateCommitted
}

func (p *sidecarProgressPublisher[S]) applyProgress(
	ctx context.Context,
	mu *sync.Mutex,
	closed *bool,
	current **S,
	now func() time.Time,
	interval time.Duration,
	publish func(S),
	apply func(*S) (changed bool, immediate bool),
) {
	p.publishMu.Lock()
	defer p.publishMu.Unlock()
	mu.Lock()
	if *closed || *current == nil {
		mu.Unlock()
		return
	}
	changed, immediate := apply(*current)
	if !changed {
		mu.Unlock()
		return
	}
	p.commits++
	var toPublish *S
	wait := interval - now().Sub(p.lastProgress)
	if immediate || wait <= 0 {
		snap := p.takeSnapshotLocked(*current, now)
		toPublish = &snap
	} else if p.timer == nil {
		p.timerID++
		id := p.timerID
		p.timer = time.AfterFunc(wait, func() {
			p.flush(ctx, mu, closed, current, now, publish, id)
		})
	}
	mu.Unlock()
	if toPublish != nil {
		publish(*toPublish)
	}
}

func (p *sidecarProgressPublisher[S]) flush(
	ctx context.Context,
	mu *sync.Mutex,
	closed *bool,
	current **S,
	now func() time.Time,
	publish func(S),
	id uint64,
) {
	p.publishMu.Lock()
	defer p.publishMu.Unlock()
	mu.Lock()
	if *closed || ctx.Err() != nil || *current == nil || p.timer == nil || p.timerID != id {
		mu.Unlock()
		return
	}
	snapshot := p.takeSnapshotLocked(*current, now)
	mu.Unlock()
	publish(snapshot)
}

func (p *sidecarProgressPublisher[S]) takeSnapshotLocked(current *S, now func() time.Time) S {
	p.stopTimerLocked()
	p.lastProgress = now()
	return cloneJSON(*current)
}

type runningAudioLoad struct {
	model  string
	useGPU *bool
	cmd    *exec.Cmd
	job    *kitJob
	done   <-chan struct{}
}

func (r *runningAudioLoad) matches(model string, gpu *bool) bool {
	return r != nil && r.model == model && (r.useGPU == gpu || r.useGPU != nil && gpu != nil && *r.useGPU == *gpu)
}

func (r *runningAudioLoad) wait(ctx context.Context) error {
	if r == nil {
		return nil
	}
	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// A replacement must wait for the previous load to release its claim.
func (r *runningAudioLoad) stop(ctx context.Context, deadline, now time.Time) bool {
	if r == nil {
		return true
	}
	select {
	case <-r.done:
		return true
	default:
	}
	if !deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, deadline.Sub(now))
		defer cancel()
	}
	if ctx.Err() != nil {
		return false
	}
	if r.job != nil {
		r.job.cancel(ctx)
	} else if r.cmd != nil && r.cmd.Process != nil {
		_ = r.cmd.Process.Kill()
	}
	return r.wait(ctx) == nil
}

type sidecarStreamConfig struct {
	ctx              context.Context
	track            func(int) bool
	done             func()
	mu               *sync.Mutex
	jobs             map[string]int
	modelID          string
	expectedSchema   string
	legacyCommand    func() *exec.Cmd
	loadSlot         **runningAudioLoad // guarded by mu, nil for downloads
	useGPU           *bool
	hasCached        func() bool
	refresh          func(context.Context)
	refreshOnSuccess func(context.Context)
	onProgress       func(speechEventLine)
	onReleaseLocked  func()
}

func (a audioTransport) runAudioAction(ctx context.Context, tool *Tool, gen uint64, kind string, action any) (string, error) {
	defer a.library.holdKit()()
	client, err := a.localAudioClient(ctx, tool, gen)
	if err != nil {
		return "", err
	}
	raw, code, err := client.runManagement(ctx, "/v1/library/"+kind+"/actions", action)
	if err == nil && code != 0 {
		err = errors.New("Kit audio action failed")
	}
	return string(raw), err
}

// Both voice libraries acknowledge only the first real worker event. A caller
// timeout stops waiting for acceptance, not the work or its progress updates.
func (a audioTransport) streamAudioAction(ctx context.Context, deadline time.Time, tool *Tool, gen uint64, kind string, action any, dir string, cfg sidecarStreamConfig) (speechEventLine, bool) {
	failed := speechEventLine{Event: "error", Message: "Could not start the audio task."}
	if !cfg.track(1) {
		return failed, true
	}
	var cmd *exec.Cmd
	var job *kitJob
	var follow func(func(speechEventLine)) string
	if tool.hasManagement() {
		release := a.library.holdKit()
		client, err := a.localAudioClient(cfg.ctx, tool, gen)
		if err == nil {
			job, err = client.startJob(cfg.ctx, "/v1/library/"+kind+"/actions", action)
		}
		if err != nil {
			release()
			cfg.done()
			return failed, true
		}
		follow = func(emit func(speechEventLine)) string {
			defer release()
			exit, err := job.follow(cfg.ctx, func(raw []byte) {
				if ev, ok := parseSidecarEvent(raw, cfg.expectedSchema); ok {
					emit(ev)
				}
			})
			if err != nil || exit != 0 {
				return "Kit audio task failed."
			}
			return ""
		}
	} else {
		cmd = cfg.legacyCommand()
		var err error
		follow, err = legacyAudioStream(cfg.ctx, cmd, dir, cfg.expectedSchema)
		if err != nil {
			cfg.done()
			return failed, true
		}
	}
	first := make(chan speechEventLine, 1)
	done := make(chan struct{})
	var load *runningAudioLoad
	cfg.mu.Lock()
	if cfg.loadSlot != nil {
		load = &runningAudioLoad{model: cfg.modelID, useGPU: cfg.useGPU, cmd: cmd, job: job, done: done}
		*cfg.loadSlot = load
	}
	cfg.jobs[cfg.modelID]++
	cfg.mu.Unlock()
	go func() {
		defer cfg.done()
		answered, sawError := false, false
		detail := follow(func(ev speechEventLine) {
			if !answered {
				first <- ev
				answered = true
				if ev.Event == "progress" && !cfg.hasCached() {
					cfg.refresh(cfg.ctx)
				}
			}
			if ev.Event == "error" {
				sawError = true
			}
			if ev.Event == "progress" {
				cfg.onProgress(ev)
			}
		})
		cfg.mu.Lock()
		if cfg.loadSlot != nil && *cfg.loadSlot == load {
			*cfg.loadSlot = nil
		}
		close(done)
		cfg.jobs[cfg.modelID]--
		if cfg.jobs[cfg.modelID] == 0 {
			delete(cfg.jobs, cfg.modelID)
			cfg.onReleaseLocked()
		}
		cfg.mu.Unlock()
		if !answered {
			if detail != "" {
				first <- speechEventLine{Event: "error", Message: detail}
			} else {
				first <- speechEventLine{Event: "result"}
			}
		}
		if cfg.ctx.Err() != nil {
			return
		}
		if !sawError && detail == "" && cfg.refreshOnSuccess != nil {
			cfg.refreshOnSuccess(cfg.ctx)
		} else {
			cfg.refresh(cfg.ctx)
		}
	}()
	wait, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	select {
	case ev := <-first:
		return ev, true
	case <-wait.Done():
		return speechEventLine{}, false
	}
}

// Pre-management Kits must keep writing to a file across a Daemon restart.
func legacyAudioStream(ctx context.Context, cmd *exec.Cmd, dir, schema string) (func(func(speechEventLine)) string, error) {
	output, err := legacyOutput(dir)
	if err != nil {
		return nil, err
	}
	defer output.Close()
	diagnostics, err := os.CreateTemp(dir, "voice-*.err")
	if err != nil {
		_ = os.Remove(output.Name())
		return nil, err
	}
	defer diagnostics.Close()
	cleanup := func() { _ = os.Remove(output.Name()); _ = os.Remove(diagnostics.Name()) }
	process.Prepare(cmd)
	cmd.Stdout, cmd.Stderr = output, diagnostics
	if err := cmd.Start(); err != nil {
		cleanup()
		return nil, err
	}
	exited := legacyExit(cmd)
	return func(emit func(speechEventLine)) string {
		defer cleanup()
		code, err := followLegacy(ctx, output.Name(), exited, func(raw []byte) {
			if ev, ok := parseSidecarEvent(raw, schema); ok {
				emit(ev)
			}
		})
		if ctx.Err() == nil && (err != nil || code != 0) {
			if b, _ := readBounded(diagnostics.Name(), 4096); len(b) > 0 {
				return strings.TrimSpace(string(b))
			}
			return "Audio task failed."
		}
		return ""
	}, nil
}
