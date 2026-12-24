import { readFileSync } from "node:fs";
import { createRequire } from "node:module";
import { log } from "@livekit/agents";
import { nativeInferenceDisabled } from "./config.js";

type NativeInferenceSupport =
  | { readonly supported: true }
  | { readonly supported: false; readonly reason: string };

interface DetectNativeInferenceOptions {
  readonly platform?: NodeJS.Platform;
  readonly arch?: string;
  readonly readCpuInfo?: () => string;
}

const requireNative = createRequire(import.meta.url);
const requiredFlags = ["avx", "avx2", "fma"];
const loggedFallbackComponents = new Set<string>();
let hardwareSupport: NativeInferenceSupport | undefined;

// The Linux x64 binding can execute these instructions before JavaScript
// can recover. A worker may be scheduled on any reported CPU.
export function detectNativeInferenceSupport({
  platform = process.platform,
  arch = process.arch,
  readCpuInfo = () => readFileSync("/proc/cpuinfo", "utf8"),
}: DetectNativeInferenceOptions = {}): NativeInferenceSupport {
  if (platform !== "linux" || arch !== "x64") return { supported: true };

  let cpuInfo: string;
  try {
    cpuInfo = readCpuInfo();
  } catch {
    // Some containers hide /proc/cpuinfo. Preserve the default on unknown hosts.
    return { supported: true };
  }
  for (const line of cpuInfo.split(/\r?\n/)) {
    const match = /^\s*flags\s*:\s*(.*)$/i.exec(line);
    if (!match) continue;
    const flags = new Set(match[1]!.toLowerCase().split(/\s+/));
    if (!requiredFlags.every((flag) => flags.has(flag))) {
      return {
        supported: false,
        reason:
          "Linux x64 native inference requires AVX, AVX2 and FMA on every CPU",
      };
    }
  }
  return { supported: true };
}

export function getNativeInferenceSupport(): NativeInferenceSupport {
  if (nativeInferenceDisabled()) {
    return {
      supported: false,
      reason: "disabled by LINGER_DISABLE_NATIVE_INFERENCE",
    };
  }
  return (hardwareSupport ??= detectNativeInferenceSupport());
}

// The package builds its CommonJS exports dynamically, so Node cannot
// synthesize named ESM exports.
export function loadNativeInference(
  component: "silero_vad" | "local_eot",
): typeof import("@livekit/local-inference") {
  const support = getNativeInferenceSupport();
  if (support.supported) return requireNative("@livekit/local-inference");

  if (!loggedFallbackComponents.has(component)) {
    try {
      log().warn(
        { component, reason: support.reason },
        "Voice native inference is unavailable",
      );
      loggedFallbackComponents.add(component);
    } catch {
      // A prewarm can run before the LiveKit logger is ready.
    }
  }
  throw new Error(`Voice native inference unavailable: ${support.reason}`);
}
