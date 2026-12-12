package native

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"strings"

	localworkspace "github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/workspace"
)

// Antigravity speaks the Agent Client Protocol (ACP): JSON-RPC 2.0, one
// object per line, over the stdio of `agy acp`.
const (
	acpProtocolVersion = 1
	// acpAuthRequired is the error code ACP reserves for a request that needs
	// the client to authenticate first.
	acpAuthRequired = -32000
)

var errACPClosed = errors.New("ACP stream closed")

// acpError is a JSON-RPC error object.
type acpError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *acpError) Error() string {
	return fmt.Sprintf("ACP error %d: %s", e.Code, e.Message)
}

// acpErrorFailure maps a JSON-RPC error returned by Antigravity ACP to a
// structured failure code and diagnostics without inspecting prose messages.
func acpErrorFailure(err error) (string, RuntimeFailureDiagnostics) {
	if acpNeedsAuth(err) {
		return "authentication_required", RuntimeFailureDiagnostics{}
	}
	var rpc *acpError
	if !errors.As(err, &rpc) {
		return "", RuntimeFailureDiagnostics{}
	}
	apiErr, ok := decodeAPIErrorData(rpc.Data)
	if !ok {
		return "", RuntimeFailureDiagnostics{}
	}
	return ClassifyStructuredAPIError(apiErr)
}

// acpCapabilities records the ACP session methods the server advertises during
// initialize.
type acpCapabilities struct {
	SessionList   bool
	SessionResume bool
}

func (c acpCapabilities) supportsResidency() bool {
	return c.SessionList && c.SessionResume
}

func acpCapabilityPresent(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) && !bytes.Equal(trimmed, []byte("false"))
}

// acpInitialize performs the ACP handshake, checks the protocol version, and
// returns the server's advertised session capabilities.
func acpInitialize(ctx context.Context, conn *acpConn) (acpCapabilities, error) {
	raw, err := conn.call(ctx, "initialize", map[string]any{
		"protocolVersion":    acpProtocolVersion,
		"clientCapabilities": map[string]any{"fs": map[string]any{"readTextFile": false, "writeTextFile": false}, "terminal": false},
		"clientInfo":         map[string]any{"name": "linger-computer", "version": "1.0.0"},
	})
	if err != nil {
		return acpCapabilities{}, err
	}
	type sessionCapabilities struct {
		List   json.RawMessage `json:"list"`
		Resume json.RawMessage `json:"resume"`
	}
	var result struct {
		ProtocolVersion   int `json:"protocolVersion"`
		AgentCapabilities *struct {
			SessionCapabilities      *sessionCapabilities `json:"sessionCapabilities"`
			SessionCapabilitiesSnake *sessionCapabilities `json:"session_capabilities"`
		} `json:"agentCapabilities"`
	}
	if json.Unmarshal(raw, &result) != nil || result.ProtocolVersion != acpProtocolVersion {
		return acpCapabilities{}, errors.New("Antigravity ACP protocol version is unsupported")
	}
	var caps acpCapabilities
	if result.AgentCapabilities != nil {
		sc := result.AgentCapabilities.SessionCapabilities
		if sc == nil {
			sc = result.AgentCapabilities.SessionCapabilitiesSnake
		}
		if sc != nil {
			caps.SessionList = acpCapabilityPresent(sc.List)
			caps.SessionResume = acpCapabilityPresent(sc.Resume)
		}
	}
	return caps, nil
}

// antigravityAPIKeyEnv are the variables Antigravity reads a Gemini API key
// from when the Google sign-in is absent.
var antigravityAPIKeyEnv = []string{"GEMINI_API_KEY", "GOOGLE_API_KEY"}

// acpOpenSession runs open; when Antigravity reports that it needs
// authentication and the environment carries a Gemini API key, it selects
// the API-key method once and runs open again. A Google sign-in is used
// as is, so a key in the environment never replaces it.
func acpOpenSession(ctx context.Context, conn *acpConn, env map[string]string, open func() (json.RawMessage, error)) (json.RawMessage, error) {
	raw, err := open()
	if !acpNeedsAuth(err) || !antigravityHasAPIKey(env) {
		return raw, err
	}
	if _, authErr := conn.call(ctx, "authenticate", map[string]any{"methodId": "gemini-api-key"}); authErr != nil {
		return nil, err
	}
	return open()
}

func acpNeedsAuth(err error) bool {
	var rpc *acpError
	return errors.As(err, &rpc) && rpc.Code == acpAuthRequired
}

func antigravityHasAPIKey(env map[string]string) bool {
	for _, key := range antigravityAPIKeyEnv {
		if strings.TrimSpace(localworkspace.EnvLookup(env, key)) != "" {
			return true
		}
	}
	return false
}

// acpSession is the part of a session/new or session/load result the
// adapter reads.
type acpSession struct {
	SessionID string `json:"sessionId"`
	Models    *struct {
		AvailableModels []struct {
			ModelID string `json:"modelId"`
			Name    string `json:"name"`
		} `json:"availableModels"`
		CurrentModelID string `json:"currentModelId"`
	} `json:"models"`
	ConfigOptions []acpConfigOption `json:"configOptions"`
}

type acpConfigOption struct {
	ID           string `json:"id"`
	Category     string `json:"category"`
	CurrentValue string `json:"currentValue"`
	Options      []struct {
		Value string `json:"value"`
		Name  string `json:"name"`
	} `json:"options"`
}

// acpConfigValue returns the CurrentValue of the config option matching id,
// falling back to matching Category == id.
func acpConfigValue(options []acpConfigOption, id string) string {
	for _, option := range options {
		if option.ID == id {
			return option.CurrentValue
		}
	}
	for _, option := range options {
		if option.Category == id {
			return option.CurrentValue
		}
	}
	return ""
}
