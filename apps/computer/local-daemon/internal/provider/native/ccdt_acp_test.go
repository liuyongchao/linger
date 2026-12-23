package native

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

var ccdtNode = flag.String("ccdt-node", "", "Node executable for the opt-in offline CCDT contract fixture")
var ccdtSource = flag.String("ccdt-source", "", "Installed CCDT program source, read only")

func ccdtFixture(t *testing.T, agent string) (*ccdtACPClient, context.Context) {
	t.Helper()
	if *ccdtNode == "" || *ccdtSource == "" {
		t.Skip("offline installed-translator fixture requires -ccdt-node and -ccdt-source")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	_, file, _, _ := runtime.Caller(0)
	fixture := filepath.Join(filepath.Dir(file), "../../../../../../work/ccdt/acp-offline-server.mjs")
	cmd := exec.CommandContext(ctx, *ccdtNode, fixture, *ccdtSource)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Wait()
		if stderr.Len() > 0 {
			t.Log(stderr.String())
		}
	})
	client := newCCDTACPClient(stdin, agent, "context-1")
	go client.conn.serve(stdout)
	return client, ctx
}

func TestCCDTACPRefusesUntrustedFramesAndBindings(t *testing.T) {
	var wire bytes.Buffer
	client := newCCDTACPClient(&wire, "agent-a", "context-a")
	for _, saved := range []ccdtCheckpoint{
		{Provider: "claude", AgentID: "agent-a", ContextKey: "context-a", SessionID: "s"},
		{Provider: "ccdt", AgentID: "agent-a", ContextKey: "context-b", SessionID: "s"},
		{Provider: "ccdt", AgentID: "agent-b", ContextKey: "context-a", SessionID: "s"},
	} {
		if _, err := client.open(context.Background(), "/fixture", &saved); err == nil {
			t.Fatal("invalid checkpoint accepted")
		}
		if wire.Len() != 0 {
			t.Fatal("invalid checkpoint reached the protocol")
		}
	}
	client.sessionID = "session-a"
	emitted := false
	client.stream = func(string) { emitted = true }
	client.handle(acpFrame{Method: "session/update", Params: json.RawMessage(`{"sessionId":"session-b","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"wrong"}}}`)})
	if emitted || client.streamErr == nil {
		t.Fatal("foreign session update was not rejected")
	}
	client.handle(acpFrame{ID: json.RawMessage(`"permission-1"`), Method: "session/request_permission", Params: json.RawMessage(`{"sessionId":"session-a","options":[{"optionId":"allow","kind":"allow_always"},{"optionId":"deny-id","kind":"reject_once"}]}`)})
	var reply struct {
		Result struct {
			Outcome struct {
				Outcome  string `json:"outcome"`
				OptionID string `json:"optionId"`
			} `json:"outcome"`
		} `json:"result"`
	}
	if err := json.Unmarshal(wire.Bytes(), &reply); err != nil {
		t.Fatal(err)
	}
	if reply.Result.Outcome.OptionID != "deny-id" {
		t.Fatalf("permission was not rejected: %s", wire.String())
	}
	wire.Reset()
	client.handle(acpFrame{ID: json.RawMessage(`2`), Method: "fs/read_text_file", Params: json.RawMessage(`{}`)})
	var refusal struct {
		Error acpError `json:"error"`
	}
	if err := json.Unmarshal(wire.Bytes(), &refusal); err != nil || refusal.Error.Code != -32601 {
		t.Fatalf("unsupported client tool: %s", wire.String())
	}
}

func TestCCDTACPInstalledTranslatorFailures(t *testing.T) {
	for _, scenario := range []string{"fail", "rpc-error", "auth-error", "disconnect", "cancel", "context-cancel"} {
		t.Run(scenario, func(t *testing.T) {
			client, ctx := ccdtFixture(t, "agent-a")
			checkpoint, err := client.open(ctx, "/fixture/a", nil)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "cancel" || scenario == "context-cancel" {
				turnCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				stop, err := client.prompt(turnCtx, "wait", func(string) {
					if scenario == "cancel" {
						if err := client.cancel(); err != nil {
							t.Error(err)
						}
					} else {
						cancel()
					}
				})
				if scenario == "cancel" && (err != nil || stop != "cancelled") {
					t.Fatalf("cancel: %q %v", stop, err)
				}
				if scenario == "context-cancel" && !errors.Is(err, context.Canceled) {
					t.Fatalf("context cancel: %v", err)
				}
				if scenario == "context-cancel" {
					if _, err := client.open(ctx, "/fixture/a", &checkpoint); err == nil {
						t.Fatal("interrupted transport reused before replacement")
					}
				}
				return
			}
			_, err = client.prompt(ctx, scenario, nil)
			if err == nil {
				t.Fatal("expected explicit failure")
			}
			if scenario == "rpc-error" {
				var rpc *acpError
				if !errors.As(err, &rpc) || rpc.Code != -32042 {
					t.Fatal(err)
				}
			}
			if scenario == "auth-error" {
				var rpc *acpError
				if !errors.As(err, &rpc) || rpc.Code != -32000 {
					t.Fatal(err)
				}
			}
			if scenario == "fail" {
				var rpc *acpError
				if !errors.As(err, &rpc) || rpc.Code != -32603 {
					t.Fatal(err)
				}
			}
			if scenario == "disconnect" {
				return
			}
			checkpoint.SessionID = "missing"
			if _, err = client.open(ctx, "/fixture/a", &checkpoint); err == nil {
				t.Fatal("missing resume silently created a session")
			}
		})
	}
}

func TestCCDTACPInstalledTranslatorNativeRun(t *testing.T) {
	client, ctx := ccdtFixture(t, "agent-a")
	backend := &ccdtRuntime{client: client}
	spec := RunSpec{Dir: "/fixture/a"}
	for _, prompt := range []string{"first", "second"} {
		run, err := backend.Start(ctx, prompt, spec)
		if err != nil {
			t.Fatal(err)
		}
		var text strings.Builder
		for event := range run.Events {
			if event.Kind == EventText {
				text.WriteString(event.Body)
			}
		}
		outcome := <-run.Outcome
		if outcome.Status != statusCompleted || outcome.Output != text.String() || !strings.Contains(text.String(), prompt) {
			t.Fatalf("native run: %+v %q", outcome, text.String())
		}
		spec.ResumeID = outcome.SessionID
		spec.ResumeRequired = true
	}
	other, otherCtx := ccdtFixture(t, "agent-b")
	if _, err := (&ccdtRuntime{client: other}).Start(otherCtx, "other", spec); err == nil {
		t.Fatal("native run resumed another Agent")
	}
}

func TestCCDTACPInstalledTranslatorLifecycle(t *testing.T) {
	a, ctx := ccdtFixture(t, "agent-a")
	checkpoint, err := a.open(ctx, "/fixture/a", nil)
	if err != nil {
		t.Fatal(err)
	}
	if checkpoint.SessionID == "" || checkpoint.Provider != "ccdt" {
		t.Fatalf("invalid checkpoint: %+v", checkpoint)
	}
	var chunks []string
	stop, err := a.prompt(ctx, "first", func(text string) { chunks = append(chunks, text) })
	if err != nil || stop != "end_turn" || len(chunks) != 2 || chunks[0] != "fixture-a:first:" {
		t.Fatalf("stream: %v %q %v", err, stop, chunks)
	}
	restored, err := a.open(ctx, "/fixture/a", &checkpoint)
	if err != nil || restored.SessionID != checkpoint.SessionID {
		t.Fatalf("load must retain requested ID: %+v %v", restored, err)
	}
	chunks = nil
	_, err = a.prompt(ctx, "second", func(text string) { chunks = append(chunks, text) })
	if err != nil || chunks[0] != "fixture-a:second:" {
		t.Fatalf("continuation: %v %v", err, chunks)
	}
	b, bctx := ccdtFixture(t, "agent-b")
	if _, err := b.open(bctx, "/fixture/b", &checkpoint); err == nil {
		t.Fatal("cross-Agent checkpoint accepted")
	}
	if _, err := b.open(bctx, "/fixture/b", nil); err != nil {
		t.Fatal(err)
	}
	chunks = nil
	if _, err := b.prompt(bctx, "separate", func(text string) { chunks = append(chunks, text) }); err != nil || chunks[0] != "fixture-b:separate:" {
		t.Fatalf("isolation: %v %v", err, chunks)
	}
}
