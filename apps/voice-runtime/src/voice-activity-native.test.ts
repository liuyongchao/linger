import { describe, expect, it } from "vitest";
import { getNativeInferenceSupport } from "./native-inference.js";
import { SileroSpeechActivityDetector } from "./voice-activity.js";

describe("production Silero native binding", () => {
  it("loads the packaged model and classifies silence only on supported hosts", async () => {
    const support = getNativeInferenceSupport();
    if (!support.supported) {
      await expect(SileroSpeechActivityDetector.open()).rejects.toThrow(
        support.reason,
      );
      return;
    }
    const detector = await SileroSpeechActivityDetector.open();
    try {
      expect(await detector.pushPCM(new Int16Array(512))).toMatchObject([
        { throughSample: 512, speech: false },
      ]);
    } finally {
      detector.close();
    }
  });
});
