package native

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

// ccdtACPClient speaks ACP to one `ccdt acp` process. It reuses only ACP
// framing, never Antigravity authentication or launch flags.
type ccdtACPClient struct {
	// review decides a session/request_permission; nil rejects every request.
	review              func(tool string, isCommand bool, input map[string]any) bool
	conn                *acpConn
	agentID, contextKey string
	operation           sync.Mutex
	mu                  sync.Mutex
	streamMu            sync.Mutex
	sessionID           string
	stream              func(string)
	streamErr           error
	unusable            bool
	// options are the session configuration options CCDT reported last.
	options []ccdtConfigOption
}

// ccdtConfigOption is one ACP session configuration option, such as the
// model or the thinking level.
type ccdtConfigOption struct {
	ID           string `json:"id"`
	Category     string `json:"category"`
	CurrentValue string `json:"currentValue"`
	Options      []struct {
		Value string `json:"value"`
		Name  string `json:"name"`
	} `json:"options"`
}

func (o ccdtConfigOption) offers(value string) bool {
	for _, option := range o.Options {
		if option.Value == value {
			return true
		}
	}
	return false
}

type ccdtCheckpoint struct {
	Provider   string `json:"provider"`
	AgentID    string `json:"agent_id"`
	ContextKey string `json:"context_key"`
	SessionID  string `json:"session_id"`
}

// How long ccdt may take to answer each request that comes before the message.
// `ccdt acp` itself waits without limit for its service and for an old session.
var (
	ccdtRequestLimit = time.Minute
	ccdtLoadLimit    = 2 * time.Minute
)

// ErrCCDTUnresponsive reports a request ccdt did not answer in time.
var ErrCCDTUnresponsive = errors.New("no answer")

type ccdtWireError struct {
	operation string
	cause     error
}

func (e *ccdtWireError) Error() string {
	var rpc *acpError
	if errors.As(e.cause, &rpc) {
		return fmt.Sprintf("CCDT %s: ACP error %d: %s", e.operation, rpc.Code, rpc.Message)
	}
	if errors.Is(e.cause, errACPClosed) {
		return "CCDT " + e.operation + ": ACP stream closed"
	}
	return "CCDT " + e.operation + ": " + e.cause.Error()
}

func (e *ccdtWireError) Unwrap() error { return e.cause }

// callWithin sends one request that comes before the message and gives up when
// ccdt has not answered within limit.
func (c *ccdtACPClient) callWithin(ctx context.Context, limit time.Duration, method string, params any) (json.RawMessage, error) {
	bounded, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	raw, err := c.conn.call(bounded, method, params)
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return nil, fmt.Errorf("%w within %s", ErrCCDTUnresponsive, limit)
	}
	return raw, err
}

func newCCDTACPClient(writer io.Writer, agentID, contextKey string) *ccdtACPClient {
	c := &ccdtACPClient{agentID: agentID, contextKey: contextKey}
	if writer != nil {
		c.conn = newACPConn(writer, c.handle)
	}
	return c
}

func (c *ccdtACPClient) open(ctx context.Context, cwd string, saved *ccdtCheckpoint, mcpServers ...[]any) (ccdtCheckpoint, error) {
	c.operation.Lock()
	defer c.operation.Unlock()
	empty := ccdtCheckpoint{}
	c.mu.Lock()
	unusable := c.unusable
	c.mu.Unlock()
	if unusable {
		return empty, errors.New("CCDT transport must be replaced after interrupted execution")
	}
	if c.agentID == "" || c.contextKey == "" {
		return empty, errors.New("CCDT requires an Agent and context binding")
	}
	if saved != nil && (saved.Provider != "ccdt" || saved.AgentID != c.agentID || saved.ContextKey != c.contextKey || saved.SessionID == "") {
		return empty, errors.New("CCDT checkpoint binding mismatch")
	}
	c.mu.Lock()
	c.sessionID = ""
	c.mu.Unlock()
	raw, err := c.callWithin(ctx, ccdtRequestLimit, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}})
	if err != nil {
		return empty, &ccdtWireError{operation: "initialize", cause: err}
	}
	var handshake struct {
		ProtocolVersion   int `json:"protocolVersion"`
		AgentCapabilities struct {
			LoadSession bool `json:"loadSession"`
		} `json:"agentCapabilities"`
	}
	if err := json.Unmarshal(raw, &handshake); err != nil || handshake.ProtocolVersion != 1 {
		return empty, errors.New("CCDT unsupported ACP handshake")
	}
	method, limit := "session/new", ccdtRequestLimit
	servers := []any{}
	if len(mcpServers) > 0 && mcpServers[0] != nil {
		servers = mcpServers[0]
	}
	params := map[string]any{"cwd": cwd, "mcpServers": servers}
	if saved != nil {
		if !handshake.AgentCapabilities.LoadSession {
			return empty, errors.New("CCDT does not support loading sessions")
		}
		method, limit = "session/load", ccdtLoadLimit
		params["sessionId"] = saved.SessionID
	}
	raw, err = c.callWithin(ctx, limit, method, params)
	if err != nil {
		failure := &ccdtWireError{operation: method, cause: err}
		if saved != nil && errors.Is(err, ErrCCDTUnresponsive) {
			// A session that never loads would hold every later message, and
			// the Agent Service replaces a lost session with a new one.
			return empty, fmt.Errorf("%w: %w", ErrSessionNotFound, failure)
		}
		return empty, failure
	}
	var response struct {
		SessionID     string             `json:"sessionId"`
		ConfigOptions []ccdtConfigOption `json:"configOptions"`
	}
	if err = json.Unmarshal(raw, &response); err != nil {
		return empty, err
	}
	c.mu.Lock()
	c.options = response.ConfigOptions
	c.mu.Unlock()
	if saved != nil {
		if response.SessionID != "" && response.SessionID != saved.SessionID {
			return empty, errors.New("CCDT loaded a different session")
		}
		response.SessionID = saved.SessionID
	}
	if response.SessionID == "" {
		return empty, errors.New("CCDT returned an empty session ID")
	}
	c.mu.Lock()
	c.sessionID = response.SessionID
	c.mu.Unlock()
	return ccdtCheckpoint{Provider: "ccdt", AgentID: c.agentID, ContextKey: c.contextKey, SessionID: response.SessionID}, nil
}

func (c *ccdtACPClient) option(id string) (ccdtConfigOption, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, option := range c.options {
		if option.ID == id {
			return option, true
		}
	}
	return ccdtConfigOption{}, false
}

// setOption changes one session configuration option and remembers the
// options CCDT reports back.
func (c *ccdtACPClient) setOption(ctx context.Context, id, value string) error {
	c.mu.Lock()
	session := c.sessionID
	c.mu.Unlock()
	if session == "" {
		return errors.New("CCDT session is not open")
	}
	raw, err := c.callWithin(ctx, ccdtRequestLimit, "session/set_config_option", map[string]any{"sessionId": session, "configId": id, "value": value})
	if err != nil {
		return &ccdtWireError{operation: "set " + id, cause: err}
	}
	var response struct {
		ConfigOptions []ccdtConfigOption `json:"configOptions"`
	}
	if json.Unmarshal(raw, &response) == nil && response.ConfigOptions != nil {
		c.mu.Lock()
		c.options = response.ConfigOptions
		c.mu.Unlock()
	}
	return nil
}

// choose selects the Agent's model and thinking level; empty means CCDT's
// default for either.
func (c *ccdtACPClient) choose(ctx context.Context, model, effort string) error {
	c.operation.Lock()
	defer c.operation.Unlock()
	if model == "" {
		model = "default"
	}
	if option, ok := c.option("model"); ok {
		if !option.offers(model) {
			return fmt.Errorf("CCDT does not offer the model %q", model)
		}
		if option.CurrentValue != model {
			if err := c.setOption(ctx, "model", model); err != nil {
				return err
			}
		}
	} else if model != "default" {
		if err := c.setOption(ctx, "model", model); err != nil {
			return err
		}
	}
	if effort == "" {
		effort = "default"
	}
	option, ok := c.option("effort")
	if !ok {
		// This model has no thinking levels.
		return nil
	}
	if !option.offers(effort) {
		return fmt.Errorf("CCDT model %q does not offer the thinking level %q", model, effort)
	}
	if option.CurrentValue != effort {
		return c.setOption(ctx, "effort", effort)
	}
	return nil
}

// catalog walks every model CCDT offers and reads the thinking levels each
// accepts, by selecting it in the open session.
func (c *ccdtACPClient) catalog(ctx context.Context) ([]ccdtModel, error) {
	c.operation.Lock()
	defer c.operation.Unlock()
	models, ok := c.option("model")
	if !ok || len(models.Options) == 0 {
		return nil, errors.New("CCDT offered no models")
	}
	out := make([]ccdtModel, 0, len(models.Options))
	for _, choice := range models.Options {
		if err := c.setOption(ctx, "model", choice.Value); err != nil {
			return nil, err
		}
		model := ccdtModel{ID: choice.Value, Label: choice.Name, Efforts: []string{}}
		if effort, ok := c.option("effort"); ok {
			for _, level := range effort.Options {
				if level.Value != "default" {
					model.Efforts = append(model.Efforts, level.Value)
				}
			}
		}
		out = append(out, model)
	}
	return out, nil
}

func (c *ccdtACPClient) close(ctx context.Context) {
	c.mu.Lock()
	session := c.sessionID
	c.mu.Unlock()
	if session != "" {
		_, _ = c.conn.call(ctx, "session/close", map[string]any{"sessionId": session})
	}
}

type ccdtModel struct {
	ID, Label string
	Efforts   []string
}

func (c *ccdtACPClient) prompt(ctx context.Context, text string, stream func(string)) (string, error) {
	c.operation.Lock()
	defer c.operation.Unlock()
	c.mu.Lock()
	id := c.sessionID
	c.stream = stream
	c.streamErr = nil
	c.mu.Unlock()
	defer func() { c.streamMu.Lock(); defer c.streamMu.Unlock(); c.mu.Lock(); c.stream = nil; c.mu.Unlock() }()
	if id == "" {
		return "", errors.New("CCDT session is not open")
	}
	raw, err := c.conn.call(ctx, "session/prompt", map[string]any{"sessionId": id, "prompt": []any{map[string]any{"type": "text", "text": text}}})
	if ctx.Err() != nil {
		_ = c.cancel()
		c.mu.Lock()
		c.sessionID = ""
		c.unusable = true
		c.mu.Unlock()
	}
	if err != nil {
		return "", &ccdtWireError{operation: "prompt", cause: err}
	}
	c.mu.Lock()
	streamErr := c.streamErr
	c.mu.Unlock()
	if streamErr != nil {
		return "", streamErr
	}
	var response struct {
		StopReason string `json:"stopReason"`
	}
	if err = json.Unmarshal(raw, &response); err != nil {
		return "", err
	}
	switch response.StopReason {
	case "end_turn", "cancelled", "max_tokens", "max_turn_requests", "refusal":
		return response.StopReason, nil
	}
	return "", errors.New("CCDT returned an unsupported stop reason")
}

func (c *ccdtACPClient) cancel() error {
	c.mu.Lock()
	id := c.sessionID
	c.mu.Unlock()
	if id == "" {
		return errors.New("CCDT session is not open")
	}
	return c.conn.notify("session/cancel", map[string]any{"sessionId": id})
}

func (c *ccdtACPClient) handle(frame acpFrame) {
	var params struct {
		SessionID string `json:"sessionId"`
		Update    struct {
			SessionUpdate string `json:"sessionUpdate"`
			Content       struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"update"`
		Options []struct {
			OptionID string `json:"optionId"`
			Kind     string `json:"kind"`
		} `json:"options"`
		ToolCall acpUpdate `json:"toolCall"`
	}
	if json.Unmarshal(frame.Params, &params) != nil {
		return
	}
	c.mu.Lock()
	id, stream := c.sessionID, c.stream
	c.mu.Unlock()
	if frame.Method == "session/request_permission" {
		// A request for another session, or without a review, is refused.
		call := params.ToolCall
		allow := params.SessionID == id && id != "" && c.review != nil &&
			c.review(antigravityToolName(call), call.Kind == "execute", antigravityInput(call.RawInput))
		wanted := []string{"reject_once", "reject_always"}
		if allow {
			wanted = []string{"allow_once", "allow_always"}
		}
		outcome := map[string]any{"outcome": "cancelled"}
	choose:
		for _, kind := range wanted {
			for _, option := range params.Options {
				if option.Kind == kind {
					outcome = map[string]any{"outcome": "selected", "optionId": option.OptionID}
					break choose
				}
			}
		}
		_ = c.conn.respond(frame.ID, map[string]any{"outcome": outcome})
		return
	}
	if len(frame.ID) > 0 {
		_ = c.conn.respondError(frame.ID, -32601, "CCDT client operation is unsupported")
		return
	}
	if frame.Method != "session/update" {
		return
	}
	c.streamMu.Lock()
	defer c.streamMu.Unlock()
	c.mu.Lock()
	stream = c.stream
	c.mu.Unlock()
	if stream == nil {
		return
	}
	if params.SessionID != id {
		c.mu.Lock()
		c.streamErr = errors.New("CCDT received an update for another session")
		c.mu.Unlock()
		return
	}
	if params.Update.SessionUpdate == "agent_message_chunk" && params.Update.Content.Type == "text" {
		stream(params.Update.Content.Text)
	}
}
