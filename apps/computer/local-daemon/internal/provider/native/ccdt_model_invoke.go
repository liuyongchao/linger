package native

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf16"
)

// ccdtPromptPartUnits bounds one message in UTF-16 units. CCDT saves a prompt
// above 16,000 as a file and has Claude read it with a command, which a model
// call refuses.
const ccdtPromptPartUnits = 14_000

// CCDTModelInvokeOptions configures one background model call through CCDT.
type CCDTModelInvokeOptions struct {
	// Dir is the working directory CCDT opens the call's session in.
	Dir    string
	Prompt string
	Model  string
	Effort string
	// OnDelta, when non-nil, receives reply text as CCDT streams it.
	OnDelta func(string)
}

// CCDTModelReply is what CCDT answered and why the turn stopped.
type CCDTModelReply struct {
	Text       string
	StopReason string
}

// InvokeCCDTModel answers one background model call in its own CCDT session,
// started with the bundled ccdt and closed afterwards.
func InvokeCCDTModel(ctx context.Context, env map[string]string, opts CCDTModelInvokeOptions) (CCDTModelReply, error) {
	invocation, err := ccdtLaunch(env)
	if err != nil {
		return CCDTModelReply{}, err
	}
	client := newCCDTACPClient(nil, "linger-model-invoke", "linger-model-invoke")
	proc, err := startACP(invocation, opts.Dir, nil, client.handle)
	if err != nil {
		return CCDTModelReply{}, fmt.Errorf("CCDT could not be started: %w", err)
	}
	defer proc.stop()
	client.conn = proc.conn
	return client.invokeModel(ctx, opts)
}

func (c *ccdtACPClient) invokeModel(ctx context.Context, opts CCDTModelInvokeOptions) (CCDTModelReply, error) {
	if _, err := c.open(ctx, opts.Dir, nil); err != nil {
		return CCDTModelReply{}, err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		c.close(closeCtx)
	}()
	if err := c.choose(ctx, opts.Model, opts.Effort); err != nil {
		return CCDTModelReply{}, err
	}
	// A model call reads untrusted text, such as chat logs. In this mode CCDT
	// asks before every edit and command, and without a review the client
	// refuses, so a call that cannot select the mode does not run.
	if err := c.setOption(ctx, "mode", "default"); err != nil {
		return CCDTModelReply{}, err
	}
	parts := ccdtPromptParts(opts.Prompt)
	last := len(parts) - 1
	for _, part := range parts[:last] {
		reason, err := c.prompt(ctx, part, func(string) {})
		if err != nil {
			return CCDTModelReply{}, err
		}
		if reason != "end_turn" {
			return CCDTModelReply{StopReason: reason}, nil
		}
	}
	var text strings.Builder
	reason, err := c.prompt(ctx, parts[last], func(delta string) {
		text.WriteString(delta)
		if opts.OnDelta != nil {
			opts.OnDelta(delta)
		}
	})
	return CCDTModelReply{Text: text.String(), StopReason: reason}, err
}

// ccdtPromptParts returns the messages that carry prompt: itself when it fits
// in one, otherwise numbered parts that CCDT answers only after the last.
func ccdtPromptParts(prompt string) []string {
	var parts []string
	start, units := 0, 0
	for at, char := range prompt {
		width := max(utf16.RuneLen(char), 1)
		if units+width > ccdtPromptPartUnits {
			parts = append(parts, prompt[start:at])
			start, units = at, 0
		}
		units += width
	}
	parts = append(parts, prompt[start:])
	if len(parts) == 1 {
		return parts
	}
	for index, part := range parts {
		task := "More parts follow. Reply only with OK."
		if index == len(parts)-1 {
			task = "This is the last part. Now answer the whole request, joined from all parts in order."
		}
		parts[index] = fmt.Sprintf("One request is sent in %d parts. %s\n\n<part number=\"%d\">\n%s\n</part>", len(parts), task, index+1, part)
	}
	return parts
}
