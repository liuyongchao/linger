import { Hono } from "hono";
import { expect, it, vi } from "vitest";
import {
  createLocalComputerRouteHandlers,
  registerLocalAsrTranscribeRoute,
} from "../../../../src/agent/executor/http/local-computer-http.js";
import type { LocalComputerManagement } from "../../../../src/agent/runner-gateway/local-computer-management.js";
import type { LocalAsrTranscribeCommand } from "../../../../src/agent/runner-gateway/runner-local-speech.js";

it.each([
  ["0", false],
  ["1", true],
  [undefined, undefined],
  ["other", undefined],
] as const)(
  "relays the local ASR phase and guarded preview for header %s",
  async (header, expected) => {
    const transcribeLocalAsr = vi.fn(
      async (command: LocalAsrTranscribeCommand) => ({
        text: "test",
        model: "qwen3-asr-0.6b",
        requestedDevice: "cpu",
        loopDetected: command.isFinal === false,
      }),
    );
    const handlers = createLocalComputerRouteHandlers({
      localComputerManagement: {
        transcribeLocalAsr,
      } as unknown as LocalComputerManagement,
      pathId: (ctx, name) => ctx.req.param(name) ?? "",
      readJsonBody: (ctx) => ctx.req.json(),
    });
    const app = new Hono();
    registerLocalAsrTranscribeRoute(app, handlers);
    const response = await app.request(
      "/internal/v1/voice/local-asr/transcribe",
      {
        method: "POST",
        headers: {
          "content-type": "application/json",
          ...(header ? { "X-Linger-ASR-Final": header } : {}),
        },
        body: JSON.stringify({
          tenant_id: "tenant-1",
          owner_actor_id: "actor-1",
          computer_id: "computer-1",
          audio_wav_base64: "UklGRg==",
        }),
      },
    );
    expect(response.status).toBe(200);
    expect(transcribeLocalAsr.mock.calls[0]?.[0].isFinal).toBe(expected);
    expect(await response.json()).toEqual({
      text: "test",
      model: "qwen3-asr-0.6b",
      requested_device: "cpu",
      ...(expected === false ? { loop_detected: true } : {}),
    });
  },
);
