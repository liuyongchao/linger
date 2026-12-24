package provider

import (
	"context"
	"strings"

	"github.com/simplexai-labs/linger/apps/computer/local-daemon/internal/provider/native"
)

func invokeCCDTModel(
	ctx context.Context,
	request ModelInvokeRequest,
	installed ModelInvokeRuntime,
	work, scratch string,
) ModelInvokeResult {
	if request.Mode == ModelInvokeWorkspace {
		return ModelInvokeResult{Outcome: ModelInvokeUnsupported, Reason: "CCDT background calls do not run file tools"}
	}
	instructions := request.Instructions
	if request.Mode == ModelInvokeStructured {
		instructions = structuredModelInvokeInstructions(instructions, request.OutputSchema)
	}
	invokeCtx, cancel := context.WithTimeout(ctx, modelInvokeTimeout(request.Timeout))
	defer cancel()
	reply, err := native.InvokeCCDTModel(invokeCtx, modelInvokeEnvironment(installed.Environment, scratch), native.CCDTModelInvokeOptions{
		Dir:     work,
		Prompt:  modelInvokePrompt(instructions, request.Input),
		Model:   request.Model,
		Effort:  clampModelInvokeEffort("ccdt", installed.Models, request.Model, request.ReasoningEffort),
		OnDelta: request.OnDelta,
	})
	result := ccdtModelInvokeResult(ctx, invokeCtx, reply, err)
	result.Model = request.Model
	if result.Model == "" {
		result.Model = installed.DefaultModel
	}
	return result
}

func ccdtModelInvokeResult(ctx, invokeCtx context.Context, reply native.CCDTModelReply, err error) ModelInvokeResult {
	switch {
	case err != nil || invokeCtx.Err() != nil:
		reported := ""
		if err != nil {
			reported = err.Error()
		}
		return classifyModelInvokeFailure(ctx, invokeCtx, err, "", reported)
	case reply.StopReason == "max_tokens" || len(reply.Text) > ModelInvokeMaxTextBytes:
		return ModelInvokeResult{Outcome: ModelInvokeOutputLimited, Reason: "CCDT background reply exceeds the output limit"}
	case reply.StopReason != "end_turn":
		return ModelInvokeResult{Outcome: ModelInvokeFailed, Reason: "CCDT stopped the background call: " + reply.StopReason}
	case strings.TrimSpace(reply.Text) == "":
		return ModelInvokeResult{Outcome: ModelInvokeFailed, Reason: "CCDT returned an empty reply"}
	}
	return ModelInvokeResult{Outcome: ModelInvokeCompleted, Text: reply.Text}
}
