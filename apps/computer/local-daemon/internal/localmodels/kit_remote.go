package localmodels

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/kitpolicy"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/platform/privatefs"
	wire "github.com/simplexai-labs/linger/contracts-go/runnergateway"
)

// The dot is outside the alphabet used for local deployment slugs.
const remoteKitPrefix = localPiProviderPrefix + "remote."

// IsRemoteKitModel distinguishes an explicitly configured Kit from local deployments and BYOK.
func IsRemoteKitModel(selector string) bool {
	return strings.HasPrefix(NormalizeLocalPiModel(selector), remoteKitPrefix)
}

func (c *KitClient) remoteProvider(id string) string {
	// Each model needs its own instance header, even on a shared server.
	return remoteProvider(c.origin, id)
}

func remoteProvider(origin, id string) string {
	sum := sha256.Sum256([]byte(origin + "/" + id))
	return fmt.Sprintf("%s%x", remoteKitPrefix, sum[:12])
}

// Check the inference surface at connection time. Earlier HTTP Kits only
// exposed runtime metadata.
func (c *KitClient) offersChat(ctx context.Context, specs ...DirectPiModelSpec) bool {
	raw, err := c.get(ctx, "/v1/models", "", maxStatusOutputBytes)
	type model struct {
		ID       string `json:"id"`
		Instance string `json:"instance_id"`
	}
	var doc struct {
		Data []model `json:"data"`
	}
	if err != nil || json.Unmarshal(raw, &doc) != nil || doc.Data == nil {
		return false
	}
	for _, spec := range specs {
		if !slices.Contains(doc.Data, model{spec.libraryID, spec.runtime.instanceID}) {
			return false
		}
	}
	return true
}

func (c *KitClient) remoteSpec(ctx context.Context, id string, requireAudio, connecting bool) (DirectPiModelSpec, error) {
	r, legacy, err := c.runtimeFor(ctx, id, requireAudio)
	if err != nil || r.Inference.Protocol != "openai-chat" {
		return DirectPiModelSpec{}, errors.New("no matching Kit chat model")
	}
	provider := c.remoteProvider(id)
	spec := DirectPiModelSpec{
		kit: c, libraryID: id, Provider: provider, PiModel: provider + "/" + id, Model: id, Name: id,
		API: piAPIForProtocol(r.Inference.Protocol), BaseURL: c.origin + "/v1", Efforts: r.Inference.Efforts,
	}
	spec.runtime = runtimeObservation{modelID: id, instanceID: r.InstanceID, piModel: spec.PiModel, baseURL: spec.BaseURL}
	spec.applyRuntimeFacts(kitpolicy.Current(), r)
	if legacy && connecting && !c.offersChat(ctx, spec) {
		return DirectPiModelSpec{}, errors.New("no matching Kit chat endpoint")
	}
	return spec, nil
}

type remoteLoad struct {
	spec     DirectPiModelSpec
	instance *PiModelInstance
}

func (l *Library) remoteFor(model string) *remoteLoad {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.remote[NormalizeLocalPiModel(model)]
}

// The provider binds one origin and model. Pi's models.json is a replaceable
// projection. Each independent connection survives changing the default.
type remoteConnection struct {
	Origin string `json:"origin"`
	Token  string `json:"token"`
}

var remoteProviderID = regexp.MustCompile("^" + regexp.QuoteMeta(remoteKitPrefix) + "[0-9a-f]{24}$")

func connectionPath(state, provider string) string {
	return filepath.Join(state, "remote-kits", provider+".json")
}

func readRemoteConnection(state, selector string) (remoteConnection, error) {
	provider, id, _ := strings.Cut(selector, "/")
	var conn remoteConnection
	invalid := errors.New("invalid remote Kit connection")
	if state == "" || !remoteProviderID.MatchString(provider) || !ValidModelID(id) {
		return conn, invalid
	}
	raw, err := privatefs.ReadFile(connectionPath(state, provider), 8192)
	if errors.Is(err, os.ErrNotExist) {
		// An explicit audio grant always has its own connection. Never use a
		// token from a regenerated Pi profile to send microphone data.
		if source := ReadOverlay(state); source != nil && source.RemoteAudio && NormalizeLocalPiModel(source.RuntimeModel) == selector {
			return conn, invalid
		}
		// Profiles written before independent connections had only a Pi entry.
		entry := readManagedPiModels(ManagedPiDir(state))[provider]
		origin, ok := strings.CutSuffix(entry.BaseURL, "/v1")
		if !ok || findExistingPiModel(entry, id) == nil {
			return conn, invalid
		}
		conn = remoteConnection{origin, entry.APIKey}
	} else if err != nil || json.Unmarshal(raw, &conn) != nil {
		return conn, invalid
	}
	if remoteProvider(conn.Origin, id) != provider {
		return conn, invalid
	}
	return conn, nil
}

func (m *ModelSource) saveRemoteLocked(spec DirectPiModelSpec, paths map[string]string, audio bool) (wire.ModelSourceStatus, error) {
	path := connectionPath(m.stateDir, spec.Provider)
	prior, err := privatefs.ReadFile(path, 8192)
	missing := errors.Is(err, os.ErrNotExist)
	if (err != nil && !missing) || writePrivateJSON(path, remoteConnection{spec.kit.origin, spec.kit.token}) != nil {
		return wire.ModelSourceStatus{}, &ModelSourceError{Code: CodeToolFailed, Message: "Could not save the Kit connection."}
	}
	status, err := m.saveLocalLocked([]DirectPiModelSpec{spec}, spec.PiModel, paths, audio)
	if err != nil {
		if missing {
			_ = os.Remove(path)
		} else {
			_ = writePrivateRawBytes(path, prior)
		}
	}
	return status, err
}

func (l *Library) remoteClient(selector string, prior *remoteLoad) (*KitClient, error) {
	conn, err := readRemoteConnection(l.stateDirectory, selector)
	if err != nil {
		return nil, err
	}
	if prior != nil && prior.spec.kit.origin == conn.Origin && prior.spec.kit.token == conn.Token {
		return prior.spec.kit, nil
	}
	return NewKitClient(conn.Origin, conn.Token)
}

// Refresh once at Run admission so a reload cannot silently change a running Agent's limits.
func (l *Library) ensureRemoteKit(ctx context.Context, selector string) error {
	_, id, _ := strings.Cut(selector, "/")
	failed := &LocalModelLoadError{Code: CodeToolFailed, ModelID: id}
	if !ValidModelID(id) || l.stateDirectory == "" {
		return failed
	}
	probe, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	stop := context.AfterFunc(l.ctx, cancel)
	defer stop()
	// Serialize only updates for this selector. Waiting consumes the same
	// admission budget as discovery and can be interrupted by cancellation.
	for {
		l.mu.Lock()
		wait := l.remoteChecks[selector]
		if wait == nil {
			l.remoteChecks[selector] = make(chan struct{})
			l.mu.Unlock()
			break
		}
		l.mu.Unlock()
		select {
		case <-probe.Done():
			return probe.Err()
		case <-wait:
		}
	}
	defer func() {
		l.mu.Lock()
		close(l.remoteChecks[selector])
		delete(l.remoteChecks, selector)
		l.mu.Unlock()
	}()
	if probe.Err() != nil {
		return probe.Err()
	}
	prior := l.remoteFor(selector)
	c, err := l.remoteClient(selector, prior)
	if err != nil {
		return failed
	}
	spec, err := c.remoteSpec(probe, id, false, false)
	if probe.Err() != nil {
		if prior == nil || prior.spec.kit != c {
			c.Close()
		}
		return probe.Err()
	}
	if err != nil {
		c.Close()
		if prior != nil {
			l.mu.Lock()
			delete(l.remote, selector)
			l.cancelPrefixWarmupLocked(selector)
			l.mu.Unlock()
			if prior.spec.kit != c {
				prior.spec.kit.Close()
			}
			l.runtimeChanged()
		}
		return failed
	}
	changed := prior == nil || prior.spec.kit != c || prior.spec.runtime.instanceID != spec.runtime.instanceID || prior.spec.runtime.revision != spec.runtime.revision
	if !managedPiMatchesLocalSpec(l.stateDirectory, spec) {
		if _, _, err := upsertLocalPiModelSpecs(l.stateDirectory, []DirectPiModelSpec{spec}, ""); err != nil {
			c.Close()
			return failed
		}
	}
	if !changed {
		return nil
	}
	load := &remoteLoad{spec: spec, instance: &PiModelInstance{id, selector, spec.BaseURL}}
	if prior != nil && prior.spec.kit == c && prior.spec.runtime.instanceID == spec.runtime.instanceID {
		load.instance = prior.instance
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		c.Close()
		return errLibraryClosed
	}
	l.remote[selector] = load
	l.schedulePrefixWarmupLocked(selector, spec.runtime, spec.ContextTokens, "")
	l.mu.Unlock()
	if prior != nil && prior.spec.kit != c {
		prior.spec.kit.Close()
	}
	l.runtimeChanged()
	return nil
}
