package localmodels

import (
	"context"
	"encoding/json"
	"time"
)

const maxCountBytes = 4 << 10

// MessagesPromptExceedsContext confirms overflow without running inference.
// An unavailable counter leaves the original failure intact.
func (spec DirectPiModelSpec) MessagesPromptExceedsContext(ctx context.Context, system, input string) bool {
	if spec.ContextTokens == 0 || ctx.Err() != nil {
		return false
	}
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if spec.kit == nil || !spec.runtime.countTokens || spec.runtime.instanceID == "" {
		return false
	}
	body, err := json.Marshal(map[string]string{"system": system, "input": input})
	if err != nil {
		return false
	}
	raw, err := spec.kit.instanceRequest(probe, spec.libraryID, spec.runtime.instanceID, "count-tokens", body, maxCountBytes)
	if err != nil {
		return false
	}
	var result struct {
		InputTokens uint64 `json:"input_tokens"`
	}
	return json.Unmarshal(raw, &result) == nil && probe.Err() == nil && result.InputTokens >= spec.ContextTokens
}
