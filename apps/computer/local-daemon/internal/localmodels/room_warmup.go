package localmodels

import (
	"context"
	"encoding/json"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/native"
)

// RoomWarmupPlan authorizes a single prefill. Only a conclusive denial can be cached.
type RoomWarmupPlan struct {
	Probed  bool
	Reason  string
	Request *native.PiWarmupRequest
}

func (l *Library) roomWarmupTarget(model string) runtimeObservation {
	l.mu.Lock()
	defer l.mu.Unlock()
	if remote := l.remote[NormalizeLocalPiModel(model)]; remote != nil && !remote.spec.runtime.roomWarmupDisabled {
		return remote.spec.runtime
	}
	if !l.closed && l.current != nil && l.current.Available {
		for _, row := range l.current.Models {
			if row.ID != model && !sameLocalPiModel(row.PiModel, model) {
				continue
			}
			o := l.runtimeByModel[row.ID]
			if !o.matches(row) || o.roomWarmupDisabled {
				break
			}
			return o
		}
	}
	return runtimeObservation{}
}

// ProbeRoomWarmup asks the deployment for a decision and fences it against a reload.
func (l *Library) ProbeRoomWarmup(ctx context.Context, model string) RoomWarmupPlan {
	o := l.roomWarmupTarget(model)
	if o.instanceID == "" {
		return RoomWarmupPlan{}
	}
	tool, gen := l.toolHandle.Snapshot()
	probe, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	client, id, err := l.clientForLoad(probe, model, o.modelID, tool, gen)
	if err != nil || client == nil || id != o.instanceID {
		return RoomWarmupPlan{Reason: "unavailable"}
	}
	var result RoomWarmupPlan
	raw, err := client.readInstance(probe, o.modelID, o.instanceID, "room-warmup", 8192)
	if err != nil || json.Unmarshal(raw, &result) != nil || !result.valid() {
		return RoomWarmupPlan{Reason: "unavailable"}
	}
	if current := l.roomWarmupTarget(model); current.instanceID != o.instanceID || current.baseURL != o.baseURL || (!IsRemoteKitModel(model) && gen != l.toolHandle.Generation()) {
		return RoomWarmupPlan{}
	}
	return result
}

func (plan RoomWarmupPlan) valid() bool {
	return plan.Probed && optionName.MatchString(plan.Reason) && (plan.Request == nil || validWarmupRequest(*plan.Request, "", true))
}
