package localmodels

import (
	"context"
	"encoding/json"
	"strings"
	"time"
)

// PiModelInstance identifies one continuous load. Its pointer stays stable
// across status refreshes, even when a disk fast path precedes the first one.
type PiModelInstance struct {
	id, piModel, endpoint string
}

func (l *Library) observePiModelLocked(id, piModel, endpoint string) {
	piModel = NormalizeLocalPiModel(piModel)
	endpoint = validatedLoopbackURL(endpoint)
	if !ValidModelID(id) || !strings.HasPrefix(piModel, localPiProviderPrefix) || endpoint == "" {
		delete(l.piInstances, id)
		return
	}
	next := PiModelInstance{id, piModel, endpoint}
	if current := l.piInstances[id]; current == nil || *current != next {
		l.piInstances[id] = &next
	}
}

// LoadedPiModel returns the library's current load identity, or nil for a
// selector outside the loaded local library or without cache lookup support.
func (l *Library) LoadedPiModel(piModel string) *PiModelInstance {
	piModel = NormalizeLocalPiModel(piModel)
	l.mu.Lock()
	defer l.mu.Unlock()
	if load := l.remote[piModel]; load != nil && !load.spec.runtime.cacheDisabled {
		return load.instance
	}
	if l.closed || l.stoppingCount > 0 || (l.current != nil && !l.current.Available) {
		return nil
	}
	for id, instance := range l.piInstances {
		if instance.piModel == piModel && !l.runtimeByModel[id].cacheDisabled && !l.isUnloadingLocked(id) && !l.isEngineRestartingLocked(id) {
			return instance
		}
	}
	return nil
}

// HasConversationCache asks the Kit for live model-wide disk evidence. An
// unavailable or invalid answer cannot establish that the cache is cold.
func (l *Library) HasConversationCache(ctx context.Context, instance *PiModelInstance) (present, known bool) {
	if l == nil || l.kitGate == nil || instance == nil || ctx.Err() != nil || !ValidModelID(instance.id) {
		return false, false
	}
	model := instance.id
	probe, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	if l.LoadedPiModel(instance.piModel) != instance {
		return false, false
	}
	tool, gen := l.toolHandle.Snapshot()
	client, id, err := l.clientForLoad(probe, instance.piModel, model, tool, gen)
	if err != nil {
		return false, false
	}
	if client == nil {
		return false, false
	}
	raw, err := client.readInstance(probe, model, id, "conversation-cache", cacheReplyLimit)
	if err != nil {
		return false, false
	}
	var answer struct {
		Schema  string `json:"schema"`
		ModelID string `json:"model_id"`
		Present *bool  `json:"present"`
	}
	if json.Unmarshal(raw, &answer) != nil || answer.Schema != "localmodels.conversation-cache/v1" ||
		answer.ModelID != model || answer.Present == nil {
		return false, false
	}
	if probe.Err() != nil || l.ctx.Err() != nil || (!IsRemoteKitModel(instance.piModel) && l.toolHandle.Generation() != gen) || l.LoadedPiModel(instance.piModel) != instance {
		return false, false
	}
	return *answer.Present, true
}

const cacheReplyLimit = 4096
