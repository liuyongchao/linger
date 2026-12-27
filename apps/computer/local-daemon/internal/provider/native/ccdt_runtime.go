package native

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/ccdtlink"
	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/permission"
	wire "github.com/simplexai-labs/linger/contracts-go/runnergateway"
)

// ccdtRuntime runs one Operation through the bundled `ccdt acp`: Claude Code
// on the CC Desk Tunnel service the Computer signed in to, over the Agent
// Client Protocol. Each Operation starts its own process and stops it when
// the turn ends; a later turn resumes the same CCDT session with
// session/load. The Agent's model and thinking level are selected with
// session/set_config_option from what the service offers.
type ccdtRuntime struct {
	profile Profile
	// client is injected by package-local tests in place of a process.
	client *ccdtACPClient
}

// ccdtUnloaded holds the conversations whose saved session did not load and
// whose next new session has to say that the earlier context is gone.
var ccdtUnloaded sync.Map

type ccdtConversation struct{ agentID, contextKey string }

const ccdtLostContextNote = "<system-notice>\nThe previous session did not load in time, so this is a new session. " +
	"Only the messages included with this request carry over from earlier. " +
	"Begin your reply by telling the user this, in their language.\n</system-notice>"

// ccdtLaunch resolves the bundled ccdt and the environment it runs in.
func ccdtLaunch(env map[string]string) (Invocation, error) {
	manager := ccdtlink.Default()
	if manager == nil {
		return Invocation{}, errors.New("CCDT is not configured on this Computer")
	}
	if !manager.Snapshot().Configured() {
		return Invocation{}, errors.New("CCDT is not configured on this Computer; connect it in Settings → Models → CCDT")
	}
	install, err := ccdtlink.Locate(env)
	if err != nil {
		return Invocation{}, fmt.Errorf("CCDT could not be found: %w", err)
	}
	return ccdtInvocation(install.Node, install.Leading(), manager.Env(env)), nil
}

func (r *ccdtRuntime) Start(ctx context.Context, prompt string, spec RunSpec) (*Run, error) {
	var saved *ccdtCheckpoint
	if spec.ResumeID != "" {
		saved = &ccdtCheckpoint{}
		if err := json.Unmarshal([]byte(spec.ResumeID), saved); err != nil {
			return nil, ErrSessionNotFound
		}
	} else if spec.ResumeRequired {
		return nil, ErrSessionNotFound
	}
	var servers []any
	if len(spec.MCPServers) > 0 {
		var err error
		if servers, err = acpMCPServers(spec.MCPServers); err != nil {
			return nil, err
		}
	}
	client := r.client
	var proc *acpProcess
	if client == nil {
		invocation, err := ccdtLaunch(r.profile.Env)
		if err != nil {
			return nil, err
		}
		client = newCCDTACPClient(nil, r.profile.AgentID, r.profile.ContextKey)
		proc, err = startACP(invocation, spec.Dir, r.profile.Logger, client.handle)
		if err != nil {
			return nil, fmt.Errorf("CCDT could not be started: %w", err)
		}
		client.conn = proc.conn
	}
	stop := func() {
		if proc != nil {
			proc.stop()
		}
	}
	client.review = func(tool string, isCommand bool, input map[string]any) bool {
		reviewer := spec.PermissionReviewer
		if reviewer == nil {
			// Without a review the Runtime runs with the Agent's full local
			// authority, as the other ACP Runtime does.
			return true
		}
		return reviewer.Review(ctx, toolReview("ccdt", tool, isCommand, input, spec.Dir)).Decision == permission.Allow
	}
	conversation := ccdtConversation{agentID: r.profile.AgentID, contextKey: r.profile.ContextKey}
	checkpoint, err := client.open(ctx, spec.Dir, saved, servers)
	if err != nil {
		stop()
		if errors.Is(err, ErrSessionNotFound) {
			ccdtUnloaded.Store(conversation, true)
		}
		return nil, err
	}
	if err := client.choose(ctx, spec.Model, spec.Effort); err != nil {
		stop()
		return nil, err
	}
	encoded, err := json.Marshal(checkpoint)
	if err != nil {
		stop()
		return nil, err
	}
	if saved == nil && strings.TrimSpace(spec.SystemPrompt) != "" {
		// ACP has no system prompt field; the first turn of a new session
		// carries the Agent's instructions ahead of the request.
		prompt = "<agent-instructions>\n" + spec.SystemPrompt + "\n</agent-instructions>\n\n" + prompt
	}
	if manager := ccdtlink.Default(); manager != nil && r.client == nil {
		// Every turn says how to reach the TeamHub CLI: the turn may resume a
		// session whose wrappers were written by an earlier daemon.
		note, err := ccdtShellBridge(manager.ShellDir(), r.profile.Env)
		if err != nil {
			stop()
			return nil, fmt.Errorf("CCDT could not prepare the TeamHub CLI: %w", err)
		}
		if note != "" {
			prompt = note + "\n\n" + prompt
		}
	}
	if saved == nil {
		if _, lost := ccdtUnloaded.LoadAndDelete(conversation); lost {
			prompt = ccdtLostContextNote + "\n\n" + prompt
		}
	}
	events := make(chan Event, 16)
	outcomes := make(chan Outcome, 1)
	go func() {
		defer close(events)
		defer close(outcomes)
		defer stop()
		// run.started carries the checkpoint the next turn resumes with.
		reused := false
		select {
		case events <- Event{Kind: EventStatus, Status: "running", TurnID: uuid.NewString(), SessionID: string(encoded), ProcessReused: &reused, SentAt: time.Now()}:
		case <-ctx.Done():
		}
		var output strings.Builder
		reason, err := client.prompt(ctx, prompt, func(text string) {
			output.WriteString(text)
			select {
			case events <- Event{Kind: EventText, Body: text, StreamingText: true}:
			case <-ctx.Done():
			}
		})
		outcome := Outcome{Status: statusCompleted, SessionID: string(encoded), Output: output.String()}
		if err != nil {
			outcome.Status = statusFailed
			outcome.Error = err.Error()
		}
		if reason == "cancelled" || ctx.Err() != nil {
			outcome.Status = statusAborted
		}
		outcomes <- outcome
	}()
	return &Run{Events: events, Outcome: outcomes}, nil
}

// ProbeCCDT opens one CCDT session in dir, reads every model the service
// offers with its thinking levels, and closes the session again.
func ProbeCCDT(ctx context.Context, install ccdtlink.Install, env map[string]string, dir string) ([]wire.RuntimeModel, error) {
	client := newCCDTACPClient(nil, "linger-connection-check", "linger-connection-check")
	proc, err := startACP(ccdtInvocation(install.Node, install.Leading(), env), dir, nil, client.handle)
	if err != nil {
		return nil, fmt.Errorf("CCDT could not be started: %w", err)
	}
	defer proc.stop()
	client.conn = proc.conn
	if _, err := client.open(ctx, dir, nil); err != nil {
		return nil, err
	}
	defer client.close(context.WithoutCancel(ctx))
	models, err := client.catalog(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]wire.RuntimeModel, 0, len(models))
	subscription := "subscription"
	for _, model := range models {
		entry := wire.RuntimeModel{ID: model.ID, Label: model.Label, AllowedReasoningEffort: model.Efforts, Link: subscription}
		if entry.Label == "" {
			entry.Label = model.ID
		}
		if model.ID == "default" {
			isDefault := true
			entry.IsDefault = &isDefault
		}
		out = append(out, entry)
	}
	return out, nil
}
