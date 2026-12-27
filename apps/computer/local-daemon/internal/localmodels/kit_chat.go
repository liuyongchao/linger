package localmodels

import (
	"context"
	"errors"
	"slices"
	"strings"

	wire "github.com/simplexai-labs/linger/contracts-go/runnergateway"
)

const (
	kitInstanceHeader = "X-LocalModels-Instance"
	kitModelHeader    = "X-LocalModels-Model"
)

// Only the inference profile uses the Kit origin. Local lifecycle, probes and
// status still refer to the original deployment, even across a Kit restart.
func (spec DirectPiModelSpec) piEndpoint() piProviderEntry {
	// Direct servers can close idle sockets before Pi reuses them.
	headers := map[string]string{"Connection": "close"}
	if c := spec.kit; c != nil {
		headers[kitInstanceHeader] = spec.runtime.instanceID
		if !IsRemoteKitModel(spec.PiModel) {
			// Existing Agent selectors contain the served alias, not the library ID.
			headers[kitModelHeader] = spec.libraryID
		}
		return piProviderEntry{BaseURL: c.origin + "/v1", APIKey: c.token, Headers: headers}
	}
	return piProviderEntry{BaseURL: strings.TrimRight(strings.TrimSpace(spec.BaseURL), "/"), APIKey: escapePiConfigLiteral(readLocalAPIKey(spec.APIKeyFile)), Headers: headers}
}

// A loaded deployment may speak another protocol. Keep the deployment
// manageable, but never project a private engine endpoint into a Kit profile.
func kitChatSpecs(specs []DirectPiModelSpec, rows []wire.LocalModel) []DirectPiModelSpec {
	return slices.DeleteFunc(specs, func(spec DirectPiModelSpec) bool {
		if spec.API == "openai-completions" {
			return false
		}
		for i := range rows {
			if rows[i].ID == spec.libraryID || sameLocalPiModel(rows[i].PiModel, spec.PiModel) {
				rows[i].PiModel = ""
			}
		}
		return true
	})
}

// A control-only Kit keeps its original profile. Once chat is advertised,
// a missing load identity must never downgrade a request to the engine.
func (c *KitClient) bindChat(specs []DirectPiModelSpec, rows []wire.LocalModel) ([]DirectPiModelSpec, error) {
	if c == nil || !c.chat {
		return specs, nil
	}
	specs = kitChatSpecs(specs, rows)
	for i := range specs {
		spec := &specs[i]
		if !ValidModelID(spec.libraryID) || !runtimeInstanceID.MatchString(spec.runtime.instanceID) ||
			!sameLocalPiModel(spec.PiModel, spec.Provider+"/"+spec.Model) ||
			IsRemoteKitModel(spec.PiModel) {
			return nil, errors.New("invalid Kit chat binding")
		}
		spec.kit = c
	}
	return specs, nil
}

func (spec DirectPiModelSpec) kitExited() bool {
	if spec.kit != nil {
		select {
		case <-spec.kit.done:
			return true
		default:
		}
	}
	return false
}

func (spec DirectPiModelSpec) matchesLiveRuntime(ctx context.Context) (bool, error) {
	probe, cancel := context.WithTimeout(ctx, firstReadTimeout)
	defer cancel()
	live, _, err := spec.kit.runtimeFor(probe, spec.libraryID, false)
	if errors.Is(err, errKitLoadMissing) {
		return false, nil
	}
	return err == nil && live.InstanceID == spec.runtime.instanceID && live.Revision == spec.runtime.revision, err
}

// A healthy port can be reused by a different load. Check the selected Kit
// runtime instead of probing the engine separately, even for non-waking calls.
func (l *Library) ensureChatBinding(ctx context.Context, selector string) (bool, error) {
	if !IsLocalRuntimeModel(selector) || IsRemoteKitModel(selector) {
		return false, nil
	}
	l.mu.Lock()
	refresh := l.current == nil || !l.current.Available
	var bound *DirectPiModelSpec
	if !refresh {
		row := l.rowLocked(func(row wire.LocalModel) bool { return sameLocalPiModel(row.PiModel, selector) })
		if row != nil && row.State == "loaded" {
			refresh = true
			for _, spec := range l.specs {
				if sameLocalPiModel(spec.PiModel, selector) && !spec.kitExited() {
					bound = &spec
					refresh = false
					break
				}
			}
		}
	}
	l.mu.Unlock()
	failed := &LocalModelLoadError{Code: CodeToolFailed, ModelID: selector}
	if bound != nil && bound.kit != nil {
		matched, err := bound.matchesLiveRuntime(ctx)
		if err != nil {
			return false, failed
		}
		if matched {
			return true, nil
		}
		refresh = true
	}
	if refresh && l.currentTool().hasModelServer() {
		if snapshot := l.Refresh(ctx); !snapshot.Available || ctx.Err() != nil {
			return false, failed
		}
		return true, nil
	}
	return false, nil
}
