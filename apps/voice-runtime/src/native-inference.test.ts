import { afterEach, describe, expect, it, vi } from "vitest";
import {
  detectNativeInferenceSupport,
  resetNativeInferenceSupportCacheForTests,
} from "./native-inference.js";
import { LocalInferenceEotDetector } from "./turn-controller.js";
import {
  RmsSpeechActivityDetector,
  SileroSpeechActivityDetector,
} from "./voice-activity.js";

const CPUINFO_WITHOUT_AVX = [
  "processor\t: 0",
  "vendor_id\t: GenuineIntel",
  "model name\t: Intel(R) Celeron(R) CPU @ 2.00GHz",
  "flags\t\t: fpu vme de pse tsc msr pae mce cx8 apic sep mtrr pge mca cmov pat pse36 clflush dts acpi mmx fxsr sse sse2 ss ht tm pbe syscall nx pdpe1gb rdtscp lm constant_tsc art arch_perfmon pebs bts rep_good nopl xtopology tsc_reliable nonstop_tsc cpuid aperfmperf tsc_known_freq pni pclmulqdq dtes64 monitor ds_cpl vmx est tm2 ssse3 sdbg cx16 xtpr pdcm sse4_1 sse4_2 x2apic movbe popcnt tsc_deadline_timer aes xsave rdrand lahf_lm 3dnowprefetch cpuid_fault cat_l2 cdp_l2 ssbd ibrs ibpb stibp ibrs_enhanced tpr_shadow vnmi flexpriority ept vpid ept_ad fsgsbase tsc_adjust smep erms mpx rdt_a rdseed smap clflushopt intel_pt sha_ni xsaveopt xsavec xgetbv1 xsaves dtherm ida arat pln pts umip rdpid md_clear arch_capabilities",
].join("\n");

const CPUINFO_WITH_AVX = [
  "processor\t: 0",
  "vendor_id\t: GenuineIntel",
  "model name\t: Intel(R) Core(TM) i7 CPU",
  "flags\t\t: fpu vme de pse tsc msr pae mce cx8 apic sep sse sse2 ssse3 sse4_1 sse4_2 avx avx2 fma",
].join("\n");

describe("native inference CPU capability detection", () => {
  const originalDisableEnv = process.env.LINGER_DISABLE_NATIVE_INFERENCE;

  afterEach(() => {
    if (originalDisableEnv === undefined) {
      delete process.env.LINGER_DISABLE_NATIVE_INFERENCE;
    } else {
      process.env.LINGER_DISABLE_NATIVE_INFERENCE = originalDisableEnv;
    }
    resetNativeInferenceSupportCacheForTests();
    vi.restoreAllMocks();
  });

  it("disables native inference on linux x64 when /proc/cpuinfo lacks avx", () => {
    const result = detectNativeInferenceSupport({
      env: {},
      platform: "linux",
      arch: "x64",
      readCpuInfo: () => CPUINFO_WITHOUT_AVX,
    });
    expect(result.supported).toBe(false);
    expect(result.reason).toContain("AVX");
  });

  it("enables native inference on linux x64 when /proc/cpuinfo includes avx", () => {
    const result = detectNativeInferenceSupport({
      env: {},
      platform: "linux",
      arch: "x64",
      readCpuInfo: () => CPUINFO_WITH_AVX,
    });
    expect(result).toEqual({ supported: true });
  });

  it("fails open on linux x64 if /proc/cpuinfo cannot be read", () => {
    const result = detectNativeInferenceSupport({
      env: {},
      platform: "linux",
      arch: "x64",
      readCpuInfo: () => {
        throw new Error("EACCES");
      },
    });
    expect(result).toEqual({ supported: true });
  });

  it("does not read /proc/cpuinfo on non-linux or non-x64 hosts", () => {
    const readCpuInfo = vi.fn(() => CPUINFO_WITHOUT_AVX);
    expect(
      detectNativeInferenceSupport({
        env: {},
        platform: "darwin",
        arch: "arm64",
        readCpuInfo,
      }),
    ).toEqual({ supported: true });
    expect(
      detectNativeInferenceSupport({
        env: {},
        platform: "linux",
        arch: "arm64",
        readCpuInfo,
      }),
    ).toEqual({ supported: true });
    expect(readCpuInfo).not.toHaveBeenCalled();
  });

  it("honors LINGER_DISABLE_NATIVE_INFERENCE override", () => {
    for (const value of ["1", "true", "YES", " on "]) {
      const disabled = detectNativeInferenceSupport({
        env: { LINGER_DISABLE_NATIVE_INFERENCE: value },
        platform: "linux",
        arch: "x64",
        readCpuInfo: () => CPUINFO_WITH_AVX,
      });
      expect(disabled.supported).toBe(false);
      expect(disabled.reason).toContain("LINGER_DISABLE_NATIVE_INFERENCE");
    }

    expect(
      detectNativeInferenceSupport({
        env: { LINGER_DISABLE_NATIVE_INFERENCE: "0" },
        platform: "linux",
        arch: "x64",
        readCpuInfo: () => CPUINFO_WITH_AVX,
      }),
    ).toEqual({ supported: true });
  });

  it("falls back to pure-JS RMS VAD and skips native prewarm when disabled", async () => {
    process.env.LINGER_DISABLE_NATIVE_INFERENCE = "1";
    resetNativeInferenceSupportCacheForTests();

    const openSpy = vi.spyOn(SileroSpeechActivityDetector, "open");
    expect(() => SileroSpeechActivityDetector.prewarm()).not.toThrow();
    expect(() => LocalInferenceEotDetector.prewarm()).not.toThrow();
    expect(openSpy).not.toHaveBeenCalled();

    const detector = await SileroSpeechActivityDetector.openPrewarmed();
    expect(detector).toBeInstanceOf(RmsSpeechActivityDetector);
    expect(openSpy).not.toHaveBeenCalled();

    const silent = await detector.pushPCM(new Int16Array(512));
    expect(silent).toMatchObject([{ throughSample: 512, speech: false }]);

    const loud = await detector.pushPCM(new Int16Array(512).fill(10_000));
    expect(loud).toMatchObject([{ throughSample: 1_024, speech: true }]);
    detector.close();

    await expect(SileroSpeechActivityDetector.open()).rejects.toThrow(
      "native inference unavailable",
    );
    expect(() => LocalInferenceEotDetector.open()).toThrow(
      "native inference unavailable",
    );
  });
});
