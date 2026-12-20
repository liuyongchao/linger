import { createHash } from "node:crypto";
import { constants, type BigIntStats } from "node:fs";
import { lstat, open, realpath } from "node:fs/promises";
import path from "node:path";

const FILE_READ_CHUNK_BYTES = 64 * 1024;
export const WSL_UNC = /^\\\\(?:wsl\.localhost|wsl\$)\\/iu;
export const CONTEXT_FILE_MAX_BYTES = 50 * 1024 * 1024;
export const ORIGINAL_FILE_MAX_BYTES = 1024 ** 3;

export type ContextRuntimeFileErrorCode =
  | "changed"
  | "too_large"
  | "unavailable";

export class ContextRuntimeFileError extends Error {
  override readonly name = "ContextRuntimeFileError";

  constructor(
    readonly code: ContextRuntimeFileErrorCode,
    message: string,
    options?: ErrorOptions,
  ) {
    super(message, options);
  }
}

interface FileDigest {
  readonly sizeBytes: number;
  readonly sha256: string;
}

export interface RuntimeFileSnapshot extends FileDigest {
  readonly content: Uint8Array<ArrayBuffer>;
}

interface VerifiedFile extends FileDigest {
  readonly witness: PathWitness;
  readonly stat: BigIntStats;
}

export const normalizeWorkspaceLogicalPath = (value: string): string => {
  if (
    typeof value !== "string" ||
    value.length === 0 ||
    value.length > 1_024 ||
    value.startsWith("/") ||
    value.includes("\\") ||
    value.includes("\0")
  ) {
    throw new TypeError(
      "Runtime file path must be a slash-separated workspace-relative path",
    );
  }
  const normalized = path.posix.normalize(value);
  if (
    normalized === "." ||
    normalized !== value ||
    normalized.startsWith("../") ||
    normalized.split("/").some((segment) => segment.length > 255)
  ) {
    throw new TypeError("Runtime file path must be normalized and contained");
  }
  return normalized;
};

export async function readExactHostFile(
  sourceRootPath: string,
  relativePath: string,
  maxSizeBytes: number,
  signal: AbortSignal,
): Promise<RuntimeFileSnapshot> {
  const chunks: Buffer[] = [];
  const { sizeBytes, sha256 } = await scan(
    readPinnedFile(sourceRootPath, relativePath, maxSizeBytes, signal),
    chunks,
  );
  return Object.freeze({
    content: Buffer.concat(chunks, sizeBytes),
    sizeBytes,
    sha256,
  });
}

export async function hashExactHostFile(
  sourceRootPath: string,
  relativePath: string,
  signal: AbortSignal,
  maxSizeBytes = ORIGINAL_FILE_MAX_BYTES,
) {
  const read = (expected?: VerifiedFile, progress?: () => void) =>
    readPinnedFile(
      sourceRootPath,
      relativePath,
      maxSizeBytes,
      signal,
      expected,
      progress,
    );
  const verified = await scan(read());
  return {
    sizeBytes: verified.sizeBytes,
    sha256: verified.sha256,
    stream: (transfer?: { signal: AbortSignal; refresh(): void }) => {
      const reader = read(verified, transfer?.refresh);
      // A server may answer before fetch finishes reading the body. End the
      // iterator normally so a late pull cannot reject after the response.
      const stop = () => void reader.return(verified).catch(() => undefined);
      if (transfer?.signal.aborted) stop();
      else transfer?.signal.addEventListener("abort", stop, { once: true });
      return new ReadableStream<Uint8Array<ArrayBuffer>>(
        {
          async pull(controller) {
            const next = await reader.next();
            if (next.done) {
              transfer?.signal.removeEventListener("abort", stop);
              controller.close();
            } else controller.enqueue(next.value);
          },
          async cancel() {
            transfer?.signal.removeEventListener("abort", stop);
            await reader.return(verified);
          },
        },
        { highWaterMark: 0 },
      );
    },
  };
}

async function scan(
  reader: AsyncGenerator<Buffer, VerifiedFile>,
  chunks?: Buffer[],
) {
  let next = await reader.next();
  while (!next.done) {
    chunks?.push(next.value);
    next = await reader.next();
  }
  return next.value;
}

async function* readPinnedFile(
  sourceRootPath: string,
  relativePath: string,
  maxSizeBytes: number,
  signal: AbortSignal,
  expected?: VerifiedFile,
  progress?: () => void,
): AsyncGenerator<Buffer<ArrayBuffer>, VerifiedFile> {
  assertPositiveInteger(maxSizeBytes, "maxSizeBytes");
  signal.throwIfAborted();
  try {
    const requestedRoot = await lstat(sourceRootPath, { bigint: true });
    if (!requestedRoot.isDirectory() || requestedRoot.isSymbolicLink()) {
      throw unavailable("Runtime file mapping source is unavailable");
    }
    const sourceRoot = await realpath(sourceRootPath);
    const canonicalRoot = await lstat(sourceRoot, { bigint: true });
    if (
      !canonicalRoot.isDirectory() ||
      canonicalRoot.isSymbolicLink() ||
      !sameIdentity(requestedRoot, canonicalRoot)
    ) {
      throw unavailable("Runtime file mapping source is unavailable");
    }

    const witness =
      expected?.witness ??
      (await capturePathWitness(sourceRoot, relativePath, signal));
    if (expected)
      await verifyPinnedPath(sourceRoot, witness, expected.stat, signal);
    if (
      process.platform === "win32" &&
      WSL_UNC.test(witness.filePath) &&
      windowsWslPathIsAlias(witness.filePath, await realpath(witness.filePath))
    ) {
      throw unavailable("Runtime file path must not contain symbolic links");
    }
    const handle = await open(
      witness.filePath,
      constants.O_RDONLY | constants.O_NOFOLLOW,
    );
    const abort = () => void handle.close().catch(() => undefined);
    signal.addEventListener("abort", abort, { once: true });
    try {
      signal.throwIfAborted();
      const before = await handle.stat({ bigint: true });
      assertUnaliasedFile(before);
      if (expected && !sameFile(expected.stat, before)) throw changed();
      if (before.size > BigInt(maxSizeBytes)) {
        throw new ContextRuntimeFileError(
          "too_large",
          "Runtime file exceeds the upload limit",
        );
      }
      await verifyPinnedPath(sourceRoot, witness, before, signal);
      const sizeBytes = Number(before.size);
      const hash = createHash("sha256");
      let offset = 0;
      while (offset <= sizeBytes) {
        signal.throwIfAborted();
        const length = Math.min(FILE_READ_CHUNK_BYTES, sizeBytes - offset + 1);
        const buffer = Buffer.allocUnsafe(length);
        const { bytesRead } = await handle.read(buffer, 0, length, offset);
        signal.throwIfAborted();
        if (bytesRead === 0) break;
        offset += bytesRead;
        if (offset > sizeBytes) throw changed();
        const chunk = buffer.subarray(0, bytesRead);
        hash.update(chunk);
        progress?.();
        yield chunk;
      }
      const sha256 = hash.digest("hex");
      if (offset !== sizeBytes || (expected && sha256 !== expected.sha256))
        throw changed();
      const after = await handle.stat({ bigint: true });
      assertUnaliasedFile(after);
      if (!sameFile(before, after)) throw changed();
      await verifyPinnedPath(sourceRoot, witness, after, signal);
      return { sizeBytes, sha256, witness, stat: after };
    } finally {
      signal.removeEventListener("abort", abort);
      await handle.close();
    }
  } catch (error) {
    if (
      error instanceof ContextRuntimeFileError ||
      error instanceof TypeError ||
      signal.aborted
    ) {
      throw error;
    }
    if (isUnavailableFileSystemError(error)) {
      throw new ContextRuntimeFileError(
        "unavailable",
        "Runtime file is unavailable",
        { cause: error },
      );
    }
    throw error;
  }
}

function sameFile(left: BigIntStats, right: BigIntStats): boolean {
  return (
    sameIdentity(left, right) &&
    left.size === right.size &&
    left.mtimeNs === right.mtimeNs &&
    left.ctimeNs === right.ctimeNs
  );
}

interface BigIntFileIdentity {
  readonly dev: bigint;
  readonly ino: bigint;
}

const assertUnaliasedFile = (metadata: {
  readonly nlink: bigint;
  isFile(): boolean;
}): void => {
  if (!metadata.isFile() || metadata.nlink !== 1n) {
    throw unavailable(
      "Runtime file must be a regular file without hardlink aliases",
    );
  }
};

interface PathWitnessEntry extends BigIntFileIdentity {
  readonly path: string;
}

interface PathWitness {
  readonly filePath: string;
  readonly entries: readonly PathWitnessEntry[];
}

const capturePathWitness = async (
  sourceRoot: string,
  relativePath: string,
  signal: AbortSignal,
): Promise<PathWitness> => {
  const segments = relativePath.split("/");
  let current = sourceRoot;
  const entries: PathWitnessEntry[] = [];
  for (const [index, segment] of segments.entries()) {
    signal.throwIfAborted();
    current = path.join(current, segment);
    const metadata = await lstat(current, { bigint: true });
    if (metadata.isSymbolicLink()) {
      throw unavailable("Runtime file path must not contain symbolic links");
    }
    if (index < segments.length - 1 && !metadata.isDirectory()) {
      throw unavailable("Runtime file path is unavailable");
    }
    if (index === segments.length - 1) assertUnaliasedFile(metadata);
    entries.push({ path: current, dev: metadata.dev, ino: metadata.ino });
  }
  return Object.freeze({
    filePath: current,
    entries: Object.freeze(entries),
  });
};

const verifyPinnedPath = async (
  sourceRoot: string,
  witness: PathWitness,
  descriptor: BigIntFileIdentity,
  signal: AbortSignal,
): Promise<void> => {
  signal.throwIfAborted();
  const resolvedFile = await realpath(witness.filePath);
  if (windowsWslPathIsAlias(witness.filePath, resolvedFile))
    throw unavailable("Runtime file path must not contain symbolic links");
  if (!containsHostPath(sourceRoot, resolvedFile)) {
    throw unavailable("Runtime file escaped its mapping source");
  }
  for (const [index, expected] of witness.entries.entries()) {
    signal.throwIfAborted();
    const current = await lstat(expected.path, { bigint: true });
    if (
      current.isSymbolicLink() ||
      !sameIdentity(expected, current) ||
      (index < witness.entries.length - 1 && !current.isDirectory())
    ) {
      throw changed();
    }
  }
  const currentFile = await lstat(witness.filePath, { bigint: true });
  assertUnaliasedFile(currentFile);
  if (currentFile.isSymbolicLink() || !sameIdentity(descriptor, currentFile)) {
    throw changed();
  }
  // Node has no portable openat(2) traversal. Rechecking every directory and
  // matching the final path to the pinned fd closes ordinary swaps, but a
  // privileged swap-out-and-back between checks remains a platform residual.
};

// The WSL UNC provider follows even leaf symlinks in Windows lstat.
// Compare canonical names without folding Linux path case.
export function windowsWslPathIsAlias(
  requested: string,
  canonical: string,
): boolean {
  if (process.platform !== "win32" || !WSL_UNC.test(requested)) return false;
  const normalize = (value: string) =>
    path.normalize(value).replace(WSL_UNC, "\\\\wsl.localhost\\");
  return normalize(requested) !== normalize(canonical);
}

const sameIdentity = (
  left: BigIntFileIdentity,
  right: BigIntFileIdentity,
): boolean => left.dev === right.dev && left.ino === right.ino;

const containsHostPath = (root: string, candidate: string): boolean => {
  const relative = path.relative(root, candidate);
  return (
    relative === "" ||
    (!relative.startsWith("..") && !path.isAbsolute(relative))
  );
};

const unavailable = (message: string): ContextRuntimeFileError =>
  new ContextRuntimeFileError("unavailable", message);

const changed = (): ContextRuntimeFileError =>
  new ContextRuntimeFileError(
    "changed",
    "Runtime file changed while it was being read",
  );

const isUnavailableFileSystemError = (
  error: unknown,
): error is NodeJS.ErrnoException =>
  error instanceof Error &&
  "code" in error &&
  ["EACCES", "EISDIR", "ELOOP", "ENOENT", "ENOTDIR", "EPERM"].includes(
    String(error.code),
  );

const assertPositiveInteger = (value: number, label: string): void => {
  if (!Number.isSafeInteger(value) || value <= 0) {
    throw new TypeError(`${label} must be a positive safe integer`);
  }
};
