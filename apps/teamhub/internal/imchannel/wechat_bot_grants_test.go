package imchannel

import (
	"encoding/json"
	"testing"

	node "github.com/simplexai-labs/linger/contracts-go/nodeservicesinternal"
)

func TestWeChatBotProposalBoundaries(t *testing.T) {
	p := node.WeChatBotProposal{Mode: "digest"}
	if _, err := validateWeChatProposal(&p, false); err != nil || p.Time == nil || *p.Time != "15:00" || p.Timezone == nil || *p.Timezone != "Asia/Shanghai" {
		t.Fatalf("unexpected suggested time: %+v %v", p, err)
	}
	for _, tc := range []struct {
		body             string
		suggest, approve bool
	}{
		{`{"mode":"manage"}`, true, false},
		{`{"mode":"manage","time":"14:00"}`, false, false},
		{`{"mode":"manage","flexible":true}`, false, false},
		{`{"mode":"digest","time":"09:00","timezone":"UTC","flexible":true}`, false, true},
		{`{"mode":"text","text":"fixed","time":"09:00","timezone":"UTC","flexible":true}`, false, true},
		{`{"mode":"text"}`, false, false},
		{`{"mode":"text","text":"   "}`, false, false},
		{`{"mode":"text","text":"exact"}`, true, false},
		{`{"mode":"text","text":"exact","time":"09:00","timezone":"UTC"}`, true, true},
		{`{"mode":"digest","time":"25:00"}`, false, false},
		{`{"mode":"digest","timezone":"Local"}`, false, false},
		{`{"mode":"digest","text":"arbitrary"}`, false, false},
		{`{"mode":"digest","time":"09:00","timezone":"UTC","names":["group"]}`, true, false},
		{`{"mode":"digest","time":"09:00","timezone":"UTC"}`, true, true},
	} {
		for _, approve := range []bool{false, true} {
			var input node.WeChatBotProposal
			if err := json.Unmarshal([]byte(tc.body), &input); err != nil {
				t.Fatal(err)
			}
			want := tc.suggest
			if approve {
				want = tc.approve
			}
			_, err := validateWeChatProposal(&input, approve)
			if (err == nil) != want {
				t.Errorf("approval=%t payload=%s err=%v", approve, tc.body, err)
			}
		}
	}
}

func TestWeChatBotScheduledPublicationShape(t *testing.T) {
	const hash = "4717970917839a66dac7f7414bdfb20accf24f8058b444388383855d27250c34"
	file := node.WeChatBotFile{Delivery: "auto", Sha256: hash, Name: "digest.png"}
	key, reply, blank := "key", "quoted", ""
	files := []node.WeChatBotFile{file}
	command := node.WeChatBotAgentRequest{Action: "scheduled_publish", SourceKey: &key, MessageId: &reply, Text: &blank, Files: &files}
	if !validScheduledCommand(command) {
		t.Fatal("valid PNG manifest rejected")
	}
	for _, mutate := range []func(*node.WeChatBotAgentRequest){
		func(r *node.WeChatBotAgentRequest) { r.Group = &key },
		func(r *node.WeChatBotAgentRequest) { r.Text = &reply },
		func(r *node.WeChatBotAgentRequest) { r.Files = nil },
		func(r *node.WeChatBotAgentRequest) {
			r.Files = &[]node.WeChatBotFile{{Name: "notes.txt", Delivery: "auto", Sha256: hash}}
		},
		func(r *node.WeChatBotAgentRequest) {
			r.Files = &[]node.WeChatBotFile{{Name: "digest.png", Delivery: "file", Sha256: hash}}
		},
	} {
		test := command
		mutate(&test)
		if validScheduledCommand(test) {
			t.Errorf("overbroad command accepted: %+v", test)
		}
	}
}
