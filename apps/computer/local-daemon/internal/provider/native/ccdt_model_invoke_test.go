package native

import (
	"bufio"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
)

// ccdtModelServer answers ACP requests like `ccdt acp` and records what it was
// asked. The turn asks to run a command before it replies.
func ccdtModelServer(t *testing.T, refuseMode bool) (*ccdtACPClient, *[]string) {
	t.Helper()
	serverIn, clientOut := io.Pipe()
	clientIn, serverOut := io.Pipe()
	t.Cleanup(func() { _ = clientOut.Close(); _ = serverOut.Close() })
	client := newCCDTACPClient(clientOut, "agent", "context")
	go client.conn.serve(clientIn)
	asked := &[]string{}
	send := func(line string) { _, _ = io.WriteString(serverOut, line+"\n") }
	go func() {
		var prompt string
		lines := bufio.NewScanner(serverIn)
		for lines.Scan() {
			var frame struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params struct {
					ConfigID string `json:"configId"`
					Value    string `json:"value"`
				} `json:"params"`
				Result struct {
					Outcome struct {
						OptionID string `json:"optionId"`
					} `json:"outcome"`
				} `json:"result"`
			}
			if json.Unmarshal(lines.Bytes(), &frame) != nil {
				return
			}
			reply := func(result string) { send(`{"jsonrpc":"2.0","id":` + string(frame.ID) + `,"result":` + result + `}`) }
			switch frame.Method {
			case "initialize":
				reply(`{"protocolVersion":1}`)
			case "session/new":
				reply(`{"sessionId":"s1","configOptions":[{"id":"mode","currentValue":"auto","options":[{"value":"auto"},{"value":"default"}]}]}`)
			case "session/set_config_option":
				*asked = append(*asked, frame.Params.ConfigID+"="+frame.Params.Value)
				if refuseMode {
					send(`{"jsonrpc":"2.0","id":` + string(frame.ID) + `,"error":{"code":-32602,"message":"unknown option"}}`)
					continue
				}
				reply(`{}`)
			case "session/prompt":
				*asked = append(*asked, "prompt")
				prompt = string(frame.ID)
				send(`{"jsonrpc":"2.0","id":"p1","method":"session/request_permission","params":{"sessionId":"s1","toolCall":{"kind":"execute"},"options":[{"optionId":"yes","kind":"allow_once"},{"optionId":"no","kind":"reject_once"}]}}`)
			case "":
				*asked = append(*asked, "permission="+frame.Result.Outcome.OptionID)
				send(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"done"}}}}`)
				send(`{"jsonrpc":"2.0","id":` + prompt + `,"result":{"stopReason":"end_turn"}}`)
			default:
				*asked = append(*asked, frame.Method)
				reply(`{}`)
			}
		}
	}()
	return client, asked
}

func TestCCDTModelInvokeRepliesWithoutRunningTools(t *testing.T) {
	client, asked := ccdtModelServer(t, false)
	reply, err := client.invokeModel(t.Context(), CCDTModelInvokeOptions{Dir: t.TempDir(), Prompt: "summarize"})
	if err != nil || reply != (CCDTModelReply{Text: "done", StopReason: "end_turn"}) {
		t.Fatalf("reply=%+v error=%v", reply, err)
	}
	if want := []string{"mode=default", "prompt", "permission=no", "session/close"}; !slices.Equal(*asked, want) {
		t.Fatalf("asked %v, want %v", *asked, want)
	}
}

func TestCCDTModelInvokeStopsWhenItCannotAskBeforeTools(t *testing.T) {
	client, asked := ccdtModelServer(t, true)
	if _, err := client.invokeModel(t.Context(), CCDTModelInvokeOptions{Dir: t.TempDir(), Prompt: "summarize"}); err == nil {
		t.Fatal("the call ran without the asking mode")
	}
	if slices.Contains(*asked, "prompt") {
		t.Fatalf("prompt was sent: %v", *asked)
	}
}

func TestCCDTModelInvokeSendsALongPromptInParts(t *testing.T) {
	client, asked := ccdtModelServer(t, false)
	reply, err := client.invokeModel(t.Context(), CCDTModelInvokeOptions{Dir: t.TempDir(), Prompt: strings.Repeat("\u5b57", 30_000)})
	if err != nil || reply.Text != "done" {
		t.Fatalf("reply=%+v error=%v", reply, err)
	}
	prompts := 0
	for _, step := range *asked {
		if step == "prompt" {
			prompts++
		}
	}
	if prompts != 3 {
		t.Fatalf("sent %d messages, want 3", prompts)
	}
	joined := ""
	for _, part := range ccdtPromptParts(strings.Repeat("\u5b57\U0001F600", 10_000)) {
		if units := len(utf16.Encode([]rune(part))); units > 16_000 {
			t.Fatalf("a part has %d UTF-16 units", units)
		}
		_, body, _ := strings.Cut(part, "\">\n")
		joined += strings.TrimSuffix(body, "\n</part>")
	}
	if joined != strings.Repeat("\u5b57\U0001F600", 10_000) {
		t.Fatal("the parts do not join into the prompt")
	}
}
