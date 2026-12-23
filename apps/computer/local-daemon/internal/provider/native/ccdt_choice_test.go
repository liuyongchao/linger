package native

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeCCDT answers ACP like the CC Desk Tunnel service: the model option
// lists every model, and the effort option follows the current model.
type fakeCCDT struct {
	mu     sync.Mutex
	model  string
	effort string
	sets   []string
}

var fakeCCDTEfforts = map[string][]string{
	"default":   {"default", "low", "high"},
	"opus":      {"default", "low", "high", "max"},
	"haiku-old": nil,
}

func (f *fakeCCDT) options() []map[string]any {
	models := []map[string]any{}
	for _, id := range []string{"default", "opus", "haiku-old"} {
		models = append(models, map[string]any{"value": id, "name": strings.ToUpper(id)})
	}
	out := []map[string]any{{"id": "model", "category": "model", "type": "select", "currentValue": f.model, "options": models}}
	if levels := fakeCCDTEfforts[f.model]; levels != nil {
		values := []map[string]any{}
		for _, level := range levels {
			values = append(values, map[string]any{"value": level, "name": level})
		}
		out = append(out, map[string]any{"id": "effort", "category": "thought_level", "type": "select", "currentValue": f.effort, "options": values})
	}
	return out
}

func (f *fakeCCDT) serve(t *testing.T, in io.Reader, out io.Writer) {
	scanner := bufio.NewScanner(in)
	for scanner.Scan() {
		var frame struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &frame) != nil || len(frame.ID) == 0 {
			continue
		}
		f.mu.Lock()
		var result any = map[string]any{}
		switch frame.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{"loadSession": true}}
		case "session/new", "session/load":
			result = map[string]any{"sessionId": "session-1", "configOptions": f.options()}
		case "session/set_config_option":
			id, _ := frame.Params["configId"].(string)
			value, _ := frame.Params["value"].(string)
			f.sets = append(f.sets, id+"="+value)
			if id == "model" {
				f.model, f.effort = value, "default"
			} else {
				f.effort = value
			}
			result = map[string]any{"configOptions": f.options()}
		}
		f.mu.Unlock()
		encoded, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": result})
		if _, err := out.Write(append(encoded, '\n')); err != nil {
			return
		}
	}
}

func fakeCCDTClient(t *testing.T, fake *fakeCCDT) (*ccdtACPClient, context.Context) {
	t.Helper()
	clientRead, serverWrite := io.Pipe()
	serverRead, clientWrite := io.Pipe()
	t.Cleanup(func() { _ = clientWrite.Close(); _ = serverWrite.Close() })
	go fake.serve(t, serverRead, serverWrite)
	client := newCCDTACPClient(clientWrite, "agent-a", "context-a")
	go client.conn.serve(clientRead)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	if _, err := client.open(ctx, "/fixture", nil); err != nil {
		t.Fatal(err)
	}
	return client, ctx
}

func TestCCDTCatalogReadsEveryModelWithItsThinkingLevels(t *testing.T) {
	fake := &fakeCCDT{model: "default", effort: "default"}
	client, ctx := fakeCCDTClient(t, fake)
	models, err := client.catalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, model := range models {
		got = append(got, model.ID+":"+strings.Join(model.Efforts, ","))
	}
	if strings.Join(got, " ") != "default:low,high opus:low,high,max haiku-old:" {
		t.Fatalf("catalog = %v", got)
	}
}

func TestCCDTChoosesTheAgentModelAndThinkingLevel(t *testing.T) {
	fake := &fakeCCDT{model: "default", effort: "default"}
	client, ctx := fakeCCDTClient(t, fake)
	if err := client.choose(ctx, "opus", "max"); err != nil {
		t.Fatal(err)
	}
	if err := client.choose(ctx, "opus", "max"); err != nil {
		t.Fatal(err)
	}
	// A model without thinking levels ignores the level.
	if err := client.choose(ctx, "haiku-old", "high"); err != nil {
		t.Fatal(err)
	}
	// Empty selects CCDT's defaults again.
	if err := client.choose(ctx, "", ""); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(fake.sets, " "); got != "model=opus effort=max model=haiku-old model=default" {
		t.Fatalf("set_config_option calls = %s", got)
	}
	if err := client.choose(ctx, "missing-model", ""); err == nil {
		t.Fatal("an unknown model was accepted")
	}
	if err := client.choose(ctx, "opus", "ultra"); err == nil {
		t.Fatal("an unknown thinking level was accepted")
	}
}
