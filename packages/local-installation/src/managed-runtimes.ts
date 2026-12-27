import { readRuntimeProfile } from "./runtime-profile.js";
import { stat } from "node:fs/promises";
import { homedir } from "node:os";
import path from "node:path";
import { readLinkedRuntimes, readSetupChoice } from "./setup-selection.js";
import { readPrivate } from "./instance.js";
import {
  localmodelsStateDirectory,
  localmodelsToolsDirectory,
} from "./localmodels-tool.js";
import type { InstallOutcome } from "./events.js";
import type { PreparationOptions } from "./dependencies.js";
import { semverAtLeast } from "./runtime-version.js";
import {
  probeRuntimesWithDaemon,
  type DaemonRuntimeObservation,
  type DaemonRuntimeStatus,
} from "./daemon-runtime-probe.js";
import {
  installRuntimeWithDaemon,
  isDaemonRuntimeSetupRuntime,
} from "./daemon-runtime-setup.js";

export type NativeRuntime = "codex" | "claude" | "pi" | "antigravity";
export type RuntimePreparationOptions = Omit<PreparationOptions, "dependency">;
export interface RuntimeDependencies {
  probeRuntimes?: typeof probeRuntimesWithDaemon;
  installWithDaemon?: typeof installRuntimeWithDaemon;
  daemonExecutable?: string;
}
export interface RuntimeDescriptor {
  configFingerprint?: string | null;
  computer?: { authFile?: string };
  modelConfig?: { baseUrl: string; model: string; keySaved: boolean };
  environment?: Record<string, string>;
  runtime: NativeRuntime;
  executable: string | null;
  argvPrefix: string[];
  installed: boolean;
  authenticated: boolean;
  authMode: string | null;
  status?: DaemonRuntimeStatus;
  version?: string | null;
  requiredVersion?: string | null;
  loginCommand: {
    executable: string;
    args: string[];
    env: Record<string, string>;
  } | null;
  deviceLoginCommand?: {
    executable: string;
    args: string[];
    env: Record<string, string>;
  } | null;
}
const root = (home: string) =>
  path.join(path.resolve(home), "runtime", "harness");
const bundledPiRoot = (home: string) =>
  path.join(path.resolve(home), "runtime", "bundled-pi");
const versionFailures: Record<string, string> = {
  RUNTIME_VERSION_TIMEOUT:
    "Runtime version verification timed out after two bounded attempts.",
  RUNTIME_VERSION_EXECUTION_FAILED: "Runtime version executable failed.",
  RUNTIME_VERSION_MISMATCH: "Runtime did not report the approved version.",
};
export function runtimeVersionFailure(
  value: unknown,
): { code: string; message: string } | undefined {
  const code = (value as { code?: unknown } | null)?.code;
  return typeof code === "string" && Object.hasOwn(versionFailures, code)
    ? { code, message: versionFailures[code]! }
    : undefined;
}
function isRuntimeDescriptor(value: unknown): value is RuntimeDescriptor {
  if (!value || typeof value !== "object") return false;
  const row = value as Partial<RuntimeDescriptor>;
  return (
    typeof row.runtime === "string" &&
    ["codex", "claude", "pi", "antigravity"].includes(row.runtime) &&
    typeof row.installed === "boolean" &&
    typeof row.authenticated === "boolean" &&
    Array.isArray(row.argvPrefix)
  );
}
function inspectionFromDescriptor(
  runtime: NativeRuntime,
  row: RuntimeDescriptor,
  platform?: NodeJS.Platform,
): RuntimeInspection {
  const targetPlatform = platform ?? process.platform;
  const quote = (value: string) =>
    targetPlatform === "win32"
      ? `'${value.replaceAll("'", "''")}'`
      : `'${value.replaceAll("'", "'\\''")}'`;
  const login = row.loginCommand;
  return {
    runtime,
    executable: row.executable ?? runtime,
    installed: row.installed,
    ready: row.authenticated,
    loginCommand: login
      ? `${targetPlatform === "win32" ? "& " : ""}${[login.executable, ...login.args].map(quote).join(" ")}`
      : "",
    ...(login
      ? {}
      : {
          loginInstructions:
            "Choose an API provider and enter its key in Linger.",
        }),
    descriptor: row,
  };
}
function defaultLoginCommands(
  runtime: NativeRuntime,
  executable: string,
): Pick<RuntimeDescriptor, "loginCommand" | "deviceLoginCommand"> {
  if (runtime === "codex") {
    return {
      loginCommand: { executable, args: ["login"], env: {} },
      deviceLoginCommand: {
        executable,
        args: ["login", "--device-auth"],
        env: {},
      },
    };
  }
  if (runtime === "claude") {
    return {
      loginCommand: { executable, args: ["auth", "login"], env: {} },
    };
  }
  if (runtime === "antigravity") {
    return {
      loginCommand: { executable, args: [], env: {} },
    };
  }
  return { loginCommand: null };
}

function isWithinRoot(baseDir: string, executable: string | null): boolean {
  if (!executable || !path.isAbsolute(executable)) return false;
  const relative = path.relative(baseDir, executable);
  return (
    !!relative &&
    relative !== ".." &&
    !relative.startsWith(`..${path.sep}`) &&
    !path.isAbsolute(relative)
  );
}

function isManagedExecutable(home: string, executable: string | null): boolean {
  return isWithinRoot(root(home), executable);
}

function isStableBundledPiExecutable(
  home: string,
  executable: string | null,
): boolean {
  return isWithinRoot(bundledPiRoot(home), executable);
}

const PROFILE_ENV_KEY: Partial<Record<NativeRuntime, string>> = {
  codex: "CODEX_HOME",
  claude: "CLAUDE_CONFIG_DIR",
  pi: "PI_CODING_AGENT_DIR",
};

export interface ModelSourceRuntimeHints {
  readonly environment: Record<string, string>;
  readonly runtimePaths: Partial<Record<NativeRuntime, string>>;
}

/**
 * Returns only the saved profile environment variable belonging to `runtime`,
 * preventing unselected runtimes' profile directories from leaking into probes.
 */
export function runtimeProfileEnvFor(
  runtime: NativeRuntime,
  environment: Readonly<Record<string, string>>,
): Record<string, string> {
  const key = PROFILE_ENV_KEY[runtime];
  if (!key) return {};
  const value = environment[key];
  return value ? { [key]: value } : {};
}

/**
 * Reads saved runtime profile environment variables and explicit runtime paths
 * from `<home>/.../model-source.json` without spawning Python.
 */
export async function readModelSourceRuntimeHints(
  home: string,
): Promise<ModelSourceRuntimeHints> {
  try {
    const raw = await readPrivate(
      path.join(localmodelsStateDirectory(home), "model-source.json"),
    );
    if (!raw) return { environment: {}, runtimePaths: {} };
    const parsed = JSON.parse(raw) as {
      schema?: unknown;
      environment?: unknown;
      runtime_paths?: unknown;
    };
    if (parsed.schema !== "localmodels.model-source/v1") {
      return { environment: {}, runtimePaths: {} };
    }
    const stateDir = localmodelsStateDirectory(home);
    const toolsDir = localmodelsToolsDirectory(home);
    const sharedLocalmodels = path.join(
      homedir(),
      ".local",
      "share",
      "localmodels",
    );
    const legacyBifrostHomes = [
      path.join(stateDir, "byok-home"),
      path.join(stateDir, "gateway-home"),
      path.join(toolsDir, "byok-home"),
      path.join(toolsDir, "gateway-home"),
      path.join(sharedLocalmodels, "tools", "byok-home"),
      path.join(sharedLocalmodels, "tools", "gateway-home"),
      path.join(sharedLocalmodels, "state", "byok-home"),
      path.join(sharedLocalmodels, "state", "gateway-home"),
    ];
    const environment: Record<string, string> = {};
    if (parsed.environment && typeof parsed.environment === "object") {
      for (const key of [
        "CODEX_HOME",
        "CLAUDE_CONFIG_DIR",
        "PI_CODING_AGENT_DIR",
      ]) {
        const val = (parsed.environment as Record<string, unknown>)[key];
        if (typeof val !== "string" || !path.isAbsolute(val)) continue;
        if (
          key !== "PI_CODING_AGENT_DIR" &&
          legacyBifrostHomes.some((legacy) => isWithinRoot(legacy, val))
        ) {
          continue;
        }
        environment[key] = val;
      }
    }
    const runtimePaths: Partial<Record<NativeRuntime, string>> = {};
    if (parsed.runtime_paths && typeof parsed.runtime_paths === "object") {
      for (const runtime of ["codex", "claude", "pi", "antigravity"] as const) {
        const val = (parsed.runtime_paths as Record<string, unknown>)[runtime];
        if (typeof val !== "string" || !path.isAbsolute(val)) continue;
        if (
          runtime === "pi" &&
          !isManagedExecutable(home, val) &&
          !isStableBundledPiExecutable(home, val)
        ) {
          continue;
        }
        runtimePaths[runtime] = val;
      }
    }
    return { environment, runtimePaths };
  } catch {
    return { environment: {}, runtimePaths: {} };
  }
}

async function isExistingFile(candidate: string): Promise<boolean> {
  try {
    return (await stat(candidate)).isFile();
  } catch {
    return false;
  }
}

export function descriptorFromDaemonObservation(
  runtime: NativeRuntime,
  obs: DaemonRuntimeObservation,
  existing?: RuntimeDescriptor,
): RuntimeDescriptor {
  const base: RuntimeDescriptor = existing ?? {
    runtime,
    executable: null,
    argvPrefix: [],
    installed: false,
    authenticated: false,
    authMode: null,
    loginCommand: null,
  };
  const executable = obs.executable ?? base.executable;
  if (obs.status === "ready") {
    return {
      ...base,
      executable,
      installed: true,
      authenticated: true,
      authMode: base.authMode ?? "authenticated",
      status: "ready",
      version: obs.version ?? null,
      requiredVersion: obs.requiredVersion ?? null,
      ...(executable && !base.loginCommand
        ? defaultLoginCommands(runtime, executable)
        : {}),
    };
  }
  if (obs.status === "authentication_required") {
    return {
      ...base,
      executable,
      installed: true,
      authenticated: false,
      authMode: null,
      status: "authentication_required",
      version: obs.version ?? null,
      requiredVersion: obs.requiredVersion ?? null,
      ...(executable && !base.loginCommand
        ? defaultLoginCommands(runtime, executable)
        : {}),
    };
  }
  if (obs.status === "incompatible") {
    return {
      ...base,
      executable,
      installed: false,
      authenticated: false,
      authMode: null,
      status: "incompatible",
      version: obs.version ?? null,
      requiredVersion: obs.requiredVersion ?? null,
    };
  }
  if (obs.status === "not_installed") {
    return {
      ...base,
      executable: null,
      installed: false,
      authenticated: false,
      authMode: null,
      status: "not_installed",
      version: null,
      requiredVersion: obs.requiredVersion ?? null,
    };
  }
  return {
    ...base,
    executable,
    installed: false,
    authenticated: false,
    authMode: null,
    status: "error",
    version: obs.version ?? null,
    requiredVersion: obs.requiredVersion ?? null,
  };
}

// Login can precede the first daemon probe. Bind explicit paths and the legacy
// fixed launcher here. Only the daemon walks versioned installations.
export async function runtimeBinding(
  home: string,
  runtime: NativeRuntime,
  platform = process.platform,
  env = process.env,
): Promise<RuntimeDescriptor> {
  const hints = await readModelSourceRuntimeHints(home);
  const environment = runtimeProfileEnvFor(runtime, hints.environment);
  const explicit = env[`LINGER_${runtime.toUpperCase()}_PATH`];
  const saved = hints.runtimePaths[runtime];
  const launcher = path.join(
    root(home),
    "bin",
    platform === "win32" ? `${runtime}.exe` : runtime,
  );
  const executable =
    explicit && path.isAbsolute(explicit)
      ? explicit
      : saved &&
          !isManagedExecutable(home, saved) &&
          !isStableBundledPiExecutable(home, saved) &&
          (await isExistingFile(saved))
        ? saved
        : launcher;
  const installed = await isExistingFile(executable);
  const row: RuntimeDescriptor = {
    runtime,
    environment,
    executable: installed || executable === explicit ? executable : null,
    argvPrefix: [],
    installed,
    authenticated: false,
    authMode: null,
    loginCommand: null,
  };
  const key = PROFILE_ENV_KEY[runtime];
  if (!key) return row;
  if (environment[key]) return row;
  const profile = await readRuntimeProfile(home, runtime).catch(
    () => undefined,
  );
  if (profile) {
    const { directory } = profile;
    environment[key] = directory;
    row.configFingerprint = profile.fingerprint;
    if (runtime === "codex" && profile.contents.has("auth.json"))
      row.computer = { authFile: path.join(directory, "auth.json") };
  }
  return row;
}

export async function inspectSelectedRuntimeDescriptors(
  home: string,
  instanceRoot: string,
): Promise<RuntimeDescriptor[]> {
  const choice = await readSetupChoice({ root: instanceRoot });
  if (!choice || choice === "local-models") return [];
  const linked = await inspectLinkedRuntimeDescriptors(home, instanceRoot);
  return [await runtimeBinding(home, choice), ...linked];
}

/** The Daemon locates versioned binaries. Preserve linked profiles even before discovery. */
export async function inspectLinkedRuntimeDescriptors(
  home: string,
  instanceRoot: string,
): Promise<RuntimeDescriptor[]> {
  const choice = await readSetupChoice({ root: instanceRoot });
  if (choice !== "codex" && choice !== "claude" && choice !== "antigravity")
    return [];
  const linked = (await readLinkedRuntimes({ root: instanceRoot })).filter(
    (runtime) => runtime !== choice,
  );
  const rows = await Promise.all(
    linked.map((runtime) => runtimeBinding(home, runtime)),
  );
  return rows;
}
export function runtimeEnvironmentFromDescriptors(
  descriptors: RuntimeDescriptor[],
): NodeJS.ProcessEnv {
  const env: NodeJS.ProcessEnv = {};
  for (const row of descriptors) {
    for (const key of [
      "CODEX_HOME",
      "CLAUDE_CONFIG_DIR",
      "PI_CODING_AGENT_DIR",
    ]) {
      if (row.environment?.[key] !== undefined) env[key] = row.environment[key];
    }
    const key = `LINGER_${row.runtime.toUpperCase()}_PATH`;
    if (row.installed && row.executable) {
      if (row.argvPrefix.length)
        throw new Error(
          "The upstream Runtime descriptor requires arguments unsupported by Computer.",
        );
      env[key] = row.executable;
    }
  }
  return env;
}
function usableRuntime(row: RuntimeDescriptor): boolean {
  return (
    row.installed &&
    !!row.executable &&
    (row.status === "ready" || row.status === "authentication_required")
  );
}

export async function installNativeRuntime(
  runtime: NativeRuntime,
  options: RuntimePreparationOptions,
  dependencies: RuntimeDependencies = {},
): Promise<InstallOutcome> {
  options.signal.throwIfAborted();
  const effectiveEnv =
    options.env ??
    (options.resolveEnv ? await options.resolveEnv() : undefined);
  const effectiveOptions: RuntimePreparationOptions =
    effectiveEnv !== undefined ? { ...options, env: effectiveEnv } : options;

  // Subscription setup uses the same native installer as the running daemon.
  if (isDaemonRuntimeSetupRuntime(runtime)) {
    const binding = await runtimeBinding(
      options.home,
      runtime,
      options.platform,
      effectiveEnv,
    );
    const installViaDaemon =
      dependencies.installWithDaemon ?? installRuntimeWithDaemon;
    const daemonResult = await installViaDaemon({
      runtime,
      harnessRoot: root(options.home),
      env: { ...process.env, ...effectiveEnv, ...binding.environment },
      daemonExecutable: dependencies.daemonExecutable,
      platform: options.platform,
      signal: options.signal,
      onEvent: options.onEvent,
    });
    if (daemonResult) {
      const descriptor = descriptorFromDaemonObservation(
        runtime,
        {
          ...daemonResult,
          type: runtime,
          status: daemonResult.authenticated
            ? "ready"
            : "authentication_required",
        },
        binding,
      );
      return {
        code: 0,
        state: "ready",
        message: `${runtime} is installed. Authentication will be checked separately.`,
        details: { executable: descriptor.executable ?? runtime, descriptor },
      };
    }
  }

  const seen = await inspectRuntimeWithDaemon(
    runtime,
    effectiveOptions,
    dependencies,
  );
  if (seen && usableRuntime(seen.descriptor)) {
    return {
      code: 0,
      state: "ready",
      message: `${runtime} is installed.`,
      details: { executable: seen.executable, descriptor: seen.descriptor },
    };
  }
  throw new Error(
    `The Computer could not prepare ${runtime}. Check the runtime installation and retry.`,
  );
}

export interface RuntimeInspection {
  runtime: NativeRuntime;
  executable: string;
  installed: boolean;
  ready: boolean;
  loginCommand: string;
  loginInstructions?: string;
  descriptor: RuntimeDescriptor;
}
/**
 * Codex or Claude Code exactly as Local Computer sees it: the
 * local-computer daemon's discovery, version floor and sign-in check
 * (`probe-runtimes`), with nothing from localmodels. Undefined when no daemon
 * binary is available.
 */
export async function inspectRuntimeWithDaemon(
  runtime: NativeRuntime,
  options: Pick<RuntimePreparationOptions, "home" | "env" | "platform"> & {
    signal?: AbortSignal;
  },
  dependencies: RuntimeDependencies = {},
): Promise<RuntimeInspection | undefined> {
  const probe = dependencies.probeRuntimes ?? probeRuntimesWithDaemon;
  const binding = await runtimeBinding(
    options.home,
    runtime,
    options.platform,
    options.env,
  );
  const { executable, environment: profile } = binding;
  const observations = await probe({
    runtimes: [runtime],
    harnessRoot: root(options.home),
    ...(executable && !isManagedExecutable(options.home, executable)
      ? { configuredPaths: { [runtime]: executable } }
      : {}),
    includeBundled: true,
    env: { ...process.env, ...options.env, ...profile },
    daemonExecutable: dependencies.daemonExecutable,
    platform: options.platform,
    signal: options.signal,
  });
  const obs = observations?.find((item) => item.type === runtime);
  if (!observations) return undefined;
  const descriptor = descriptorFromDaemonObservation(
    runtime,
    obs ?? {
      type: runtime,
      status: "not_installed",
      installed: false,
      authenticated: false,
    },
    binding,
  );
  return inspectionFromDescriptor(runtime, descriptor, options.platform);
}

export async function inspectRuntime(
  runtime: NativeRuntime,
  options: Omit<RuntimePreparationOptions, "onEvent">,
  dependencies: RuntimeDependencies = {},
): Promise<RuntimeInspection> {
  const seen = await inspectRuntimeWithDaemon(runtime, options, dependencies);
  if (!seen)
    throw new Error(
      "The Computer daemon is unavailable for runtime discovery.",
    );
  return seen;
}

export async function prepareRuntime(
  runtime: NativeRuntime,
  options: RuntimePreparationOptions & {
    reuseInstalled?: boolean;
    reuseInstalledIfCompatible?: boolean;
    onDescriptor?: (descriptor: RuntimeDescriptor) => void;
  },
  dependencies: RuntimeDependencies = {},
): Promise<InstallOutcome> {
  let state: RuntimeInspection | undefined;
  let fallbackEnv = options.env;
  if (
    runtime !== "pi" ||
    options.reuseInstalled ||
    options.reuseInstalledIfCompatible
  ) {
    try {
      const existing = await inspectRuntime(runtime, options, dependencies);
      const obs = existing.descriptor;
      if (
        usableRuntime(obs) &&
        (!options.reuseInstalledIfCompatible ||
          !obs.requiredVersion ||
          semverAtLeast(obs.version ?? undefined, obs.requiredVersion))
      ) {
        options.onEvent({
          kind: "log",
          stage: "runtime",
          message: `Reusing installed ${runtime}${obs.version ? ` (${obs.version})` : ""}.\n`,
        });
        state = existing;
      } else if (!fallbackEnv && !options.resolveEnv) {
        fallbackEnv = runtimeEnvironmentFromDescriptors([obs]);
      }
    } catch (error) {
      if (options.signal.aborted) throw error;
    }
  }
  if (!state) {
    const { prepareDependencies } = await import("./dependencies.js");
    const installed = await prepareDependencies(
      {
        ...options,
        ...(fallbackEnv ? { env: fallbackEnv } : {}),
        dependency: runtime,
      },
      dependencies,
    );
    if (installed.code !== 0) return installed;
    const details = installed.details as { descriptor?: unknown } | undefined;
    // installNativeRuntime already reconciled details.descriptor with local-daemon.
    state =
      isRuntimeDescriptor(details?.descriptor) &&
      details.descriptor.runtime === runtime
        ? inspectionFromDescriptor(
            runtime,
            details.descriptor,
            options.platform,
          )
        : await inspectRuntime(runtime, options, dependencies);
  }
  options.onDescriptor?.(state.descriptor);
  if (state.ready)
    return {
      code: 0,
      state: "ready",
      message: `${runtime} is installed and authenticated.`,
      details: state,
    };
  const message = `${runtime} requires authentication. Continue in Linger or choose to sign in later; business services remain available.`;
  options.onEvent({
    kind: "stage",
    stage: "runtime",
    state: "waiting_user",
    message,
  });
  return {
    code: 4,
    state: "action_required",
    message,
    details: {
      code: "RUNTIME_AUTH_REQUIRED",
      runtime,
      executable: state.executable,
      loginCommand: state.loginCommand,
      ...(state.loginInstructions
        ? { loginInstructions: state.loginInstructions }
        : {}),
    },
  };
}
