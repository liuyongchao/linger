package localmodels

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	wire "github.com/simplexai-labs/linger/contracts-go/runnergateway"
)

type probeTarget struct{ instanceID, key string }
type activeProbe struct {
	target probeTarget
	cancel context.CancelFunc
}

// A pending key after an inconclusive measurement keeps this load at one slot.
// The Kit can still supply a measured capacity on a later status read.
func (l *Library) reconcileProbes(ctx context.Context, snapshot *wire.LocalModelsSnapshot, specs []DirectPiModelSpec) {
	observed := make(map[string]runtimeObservation, len(specs))
	for _, spec := range specs {
		if spec.runtime.instanceID != "" {
			observed[spec.libraryID] = spec.runtime
		}
	}
	replaced := false
	l.mu.Lock()
	defer func() {
		l.mu.Unlock()
		if replaced {
			l.notifyBeforeModelTeardown()
		}
	}()
	if ctx.Err() != nil || l.closed || l.ctx.Err() != nil || l.stoppingCount > 0 {
		return
	}
	pending := make(map[string]probeTarget)
	for i := range snapshot.Models {
		row := &snapshot.Models[i]
		o := observed[row.ID]
		if !o.matches(*row) {
			delete(observed, row.ID)
			continue
		}
		if o.probeKey != "" {
			pending[row.ID] = probeTarget{o.instanceID, o.probeKey}
		}
	}
	for id, old := range l.runtimeByModel {
		if next := observed[id]; next.instanceID != old.instanceID {
			replaced = true
			l.cancelPrefixWarmupLocked(id)
			// A replacement can reuse both the Pi selector and the endpoint.
			delete(l.piInstances, id)
			if next.instanceID != "" {
				l.observePiModelLocked(id, next.piModel, next.baseURL)
			}
		}
	}
	l.runtimeByModel = observed
	for id, active := range l.probes {
		if target, ok := pending[id]; !ok || active.target != target {
			active.cancel()
			delete(l.probes, id)
		}
	}
	for id, done := range l.probeAttempts {
		if pending[id] != done {
			delete(l.probeAttempts, id)
		}
	}
	for i := range snapshot.Models {
		row := &snapshot.Models[i]
		id := row.ID
		target, ok := pending[id]
		if !ok {
			continue
		}
		// Serve immediately, one request at a time until Kit confirms more slots.
		row.Concurrency = new(uint64(1))
		if l.probeAttempts[id] == target {
			continue
		}
		if _, running := l.probes[id]; !running {
			l.wg.Add(1)
			probeCtx, cancel := context.WithCancel(l.ctx)
			active := &activeProbe{target: target, cancel: cancel}
			l.probes[id] = active
			go l.runConcurrencyProbe(probeCtx, active, id)
		}
	}
}

func (l *Library) runConcurrencyProbe(ctx context.Context, probe *activeProbe, modelID string) {
	defer l.wg.Done()
	defer probe.cancel()
	started := time.Now()
	run, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	tool, gen := l.toolHandle.Snapshot()
	client, err := l.modelClient(run, tool, gen)
	if err == nil && client != nil && client.capacity {
		// Kit deduplicates measurements. Only the background refresh waits.
		var data []byte
		data, err = client.readInstance(run, modelID, probe.target.instanceID, "capacity", 4096)
		var report struct {
			Usage [][2]uint64 `json:"probe_usage"`
		}
		if err == nil && json.Unmarshal(data, &report) == nil {
			for _, pair := range report.Usage {
				recordConcurrencyProbeObservation(modelID, pair[0], pair[1])
			}
		}
	} else if err == nil {
		err = errors.New("Kit capacity probe unavailable")
	}
	if err != nil && ctx.Err() == nil {
		slog.Warn("local_models.capacity_unavailable", "model", modelID, "error", err)
	}
	l.mu.Lock()
	if l.probes[modelID] != probe || ctx.Err() != nil || l.closed {
		l.mu.Unlock()
		return
	}
	delete(l.probes, modelID)
	l.probeAttempts[modelID] = probe.target
	l.mu.Unlock()
	l.Refresh(l.ctx)
	slog.Info("local_models.capacity_check_finished", "duration_ms", time.Since(started).Milliseconds())
}

func (l *Library) cancelProbe(modelID string) bool {
	if modelID == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cancelProbeLocked(modelID)
}

func (l *Library) cancelProbeLocked(modelID string) bool {
	if modelID == "" {
		return false
	}
	delete(l.probeAttempts, modelID)
	delete(l.runtimeByModel, modelID)
	active, ok := l.probes[modelID]
	if !ok {
		return false
	}
	active.cancel()
	delete(l.probes, modelID)
	return true
}

func (l *Library) cancelAllProbes() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for id, active := range l.probes {
		active.cancel()
		delete(l.probes, id)
	}
	clear(l.probeAttempts)
	clear(l.runtimeByModel)
}
