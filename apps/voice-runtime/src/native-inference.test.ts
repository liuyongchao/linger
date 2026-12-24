import { afterEach, describe, expect, it, vi } from "vitest";
import * as config from "./config.js";
import { detectNativeInferenceSupport } from "./native-inference.js";
import { LocalInferenceEotDetector } from "./turn-controller.js";
import {
  openSegmentationVad,
  SileroSpeechActivityDetector,
} from "./voice-activity.js";

const warn = vi.fn();
vi.mock("@livekit/agents", () => ({ log: () => ({ warn }) }));

describe("native inference CPU capability detection", () => {
  afterEach(() => vi.restoreAllMocks());

  it.each([
    "flags: sse sse2",
    "flags: avx",
    "flags: avx avx2",
    "flags: avx fma",
    "flags: avx2 fma",
    "flags: avx avx2 fma4",
    "flags: avx avx2 fma\nflags: avx",
    "flags: avx\nflags: avx avx2 fma",
    "flags: avx avx2 fma\nflags:",
  ])("requires AVX, AVX2 and FMA on every CPU in %j", (cpuInfo) => {
    const result = detectNativeInferenceSupport({
      platform: "linux",
      arch: "x64",
      readCpuInfo: () => cpuInfo,
    });
    expect(result).toMatchObject({
      supported: false,
      reason: expect.stringContaining("AVX2"),
    });
  });

  it.each([
    "processor: 0\nflags\t: sse avx avx2 fma\nprocessor: 1\nflags: fma avx2 avx",
    "processor: 0\nmodel name: unknown",
  ])("allows capable CPUs and hosts without flags in %j", (cpuInfo) => {
    expect(
      detectNativeInferenceSupport({
        platform: "linux",
        arch: "x64",
        readCpuInfo: () => cpuInfo,
      }),
    ).toEqual({ supported: true });
  });

  it("preserves the default when /proc/cpuinfo is unreadable", () => {
    expect(
      detectNativeInferenceSupport({
        platform: "linux",
        arch: "x64",
        readCpuInfo: () => {
          throw new Error("EACCES");
        },
      }),
    ).toEqual({ supported: true });
  });

  it("does not read /proc/cpuinfo outside Linux x64", () => {
    const readCpuInfo = vi.fn(() => "flags: sse2");
    for (const [platform, arch] of [
      ["win32", "x64"],
      ["linux", "arm64"],
      ["darwin", "arm64"],
    ] as const) {
      expect(
        detectNativeInferenceSupport({ platform, arch, readCpuInfo }),
      ).toEqual({ supported: true });
    }
    expect(readCpuInfo).not.toHaveBeenCalled();
  });

  it("honors the explicit disable switch", () => {
    for (const value of ["1", "true", "YES", " on "]) {
      expect(
        config.nativeInferenceDisabled({
          LINGER_DISABLE_NATIVE_INFERENCE: value,
        }),
      ).toBe(true);
    }
    for (const value of [undefined, "0", "false", "no", "off"]) {
      expect(
        config.nativeInferenceDisabled({
          LINGER_DISABLE_NATIVE_INFERENCE: value,
        }),
      ).toBe(false);
    }
  });

  it("keeps neural VAD and EOT unavailable but lets segmentation use RMS", async () => {
    vi.spyOn(config, "nativeInferenceDisabled").mockReturnValue(true);
    warn.mockImplementationOnce(() => {
      throw new Error("Logger unavailable during prewarm");
    });
    SileroSpeechActivityDetector.prewarm();
    LocalInferenceEotDetector.prewarm();
    await expect(SileroSpeechActivityDetector.openPrewarmed()).rejects.toThrow(
      "LINGER_DISABLE_NATIVE_INFERENCE",
    );
    expect(() => LocalInferenceEotDetector.open()).toThrow(
      "LINGER_DISABLE_NATIVE_INFERENCE",
    );

    const detector = await openSegmentationVad();
    try {
      expect(await detector.pushPCM(new Int16Array(512))).toMatchObject([
        { throughSample: 512, speech: false },
      ]);
      expect(
        await detector.pushPCM(new Int16Array(512).fill(10_000)),
      ).toMatchObject([{ throughSample: 1_024, speech: true }]);
    } finally {
      detector.close();
    }
    await expect(SileroSpeechActivityDetector.open()).rejects.toThrow(
      "LINGER_DISABLE_NATIVE_INFERENCE",
    );
    expect(warn.mock.calls.map(([fields]) => fields.component)).toEqual([
      "silero_vad",
      "local_eot",
      "silero_vad",
    ]);
  });
});
