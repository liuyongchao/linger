import { readFileSync } from "node:fs";
import { log } from "@livekit/agents";

export interface NativeInferenceSupport {
  readonly supported: boolean;
  readonly reason?: string;
}

export interface DetectNativeInferenceOptions {
  readonly env?: NodeJS.ProcessEnv;
  readonly platform?: NodeJS.Platform;
  readonly arch?: string;
  readonly readCpuInfo?: () => string;
}

const DISABLE_VALUES = new Set(["1", "true", "yes", "on"]);

function isTruthyDisableFlag(value: string | undefined): boolean {
  if (!value) return false;
  return DISABLE_VALUES.has(value.trim().toLowerCase());
}

function cpuInfoSupportsAvx(cpuInfo: string): boolean {
  let sawFlagsLine = false;
  for (const line of cpuInfo.split(/\r?\n/)) {
    const match = /^\s*flags\s*:\s*(.*)$/i.exec(line);
    if (!match) continue;
    sawFlagsLine = true;
    const flags = match[1] ?? "";
    if (/\bavx\b/i.test(flags)) return true;
  }
  // If /proc/cpuinfo did not expose any flags lines, fail open so we do not
  // disable native inference in non-standard environments.
  return !sawFlagsLine;
}

/**
 * Checks whether the current host can safely load `@livekit/local-inference`.
 *
 * Prebuilt x86_64 Linux binaries of `@livekit/local-inference` execute AVX
 * instructions during module load / warmup and terminate the process with
 * SIGILL (which JS try/catch cannot intercept) on CPUs without AVX.
 */
export function detectNativeInferenceSupport(
  options: DetectNativeInferenceOptions = {},
): NativeInferenceSupport {
  const env = options.env ?? process.env;
  if (isTruthyDisableFlag(env.LINGER_DISABLE_NATIVE_INFERENCE)) {
    return {
      supported: false,
      reason: "disabled by LINGER_DISABLE_NATIVE_INFERENCE",
    };
  }

  const platform = options.platform ?? process.platform;
  const arch = options.arch ?? process.arch;
  if (platform === "linux" && arch === "x64") {
    try {
      const readCpuInfo =
        options.readCpuInfo ?? (() => readFileSync("/proc/cpuinfo", "utf8"));
      const cpuInfo = readCpuInfo();
      if (!cpuInfoSupportsAvx(cpuInfo)) {
        return {
          supported: false,
          reason:
            "x86_64 CPU does not advertise AVX instruction support required by @livekit/local-inference",
        };
      }
    } catch {
      // Fail open if /proc/cpuinfo cannot be read.
    }
  }

  return { supported: true };
}

let cachedEnvValue: string | undefined;
let cachedSupport: NativeInferenceSupport | undefined;
const loggedFallbackComponents = new Set<string>();

export function getNativeInferenceSupport(): NativeInferenceSupport {
  const envValue = process.env.LINGER_DISABLE_NATIVE_INFERENCE;
  if (cachedSupport && cachedEnvValue === envValue) {
    return cachedSupport;
  }
  cachedEnvValue = envValue;
  cachedSupport = detectNativeInferenceSupport();
  return cachedSupport;
}

export function isNativeInferenceSupported(): boolean {
  return getNativeInferenceSupport().supported;
}

export function logNativeInferenceFallbackOnce(
  component: string,
  reason: string,
): void {
  if (loggedFallbackComponents.has(component)) return;
  loggedFallbackComponents.add(component);
  try {
    log().warn(
      { component, reason },
      "Native @livekit/local-inference is unavailable on this host; falling back to pure-JS implementation",
    );
  } catch {
    // @livekit/agents logger is uninitialized in standalone unit harnesses.
  }
}

export function resetNativeInferenceSupportCacheForTests(): void {
  cachedEnvValue = undefined;
  cachedSupport = undefined;
  loggedFallbackComponents.clear();
}
