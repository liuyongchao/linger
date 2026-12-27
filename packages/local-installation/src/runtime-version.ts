interface ParsedSemver {
  readonly major: number;
  readonly minor: number;
  readonly patch: number;
  readonly prerelease: readonly string[];
}

const SEMVER_PATTERN =
  /^v?(\d+)\.(\d+)\.(\d+)(?:-([0-9A-Za-z.-]+))?(?:\+[0-9A-Za-z.-]+)?$/u;
const EMBEDDED_SEMVER_PATTERN =
  /(?<![0-9.])v?(\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?)(?![0-9.])/u;
const DIGITS_PATTERN = /^\d+$/u;

function parseSemver(raw: string): ParsedSemver | undefined {
  const match = SEMVER_PATTERN.exec(raw.trim());
  if (!match) return undefined;
  const major = Number(match[1]);
  const minor = Number(match[2]);
  const patch = Number(match[3]);
  if (
    !Number.isSafeInteger(major) ||
    !Number.isSafeInteger(minor) ||
    !Number.isSafeInteger(patch)
  ) {
    return undefined;
  }
  let prerelease: string[] = [];
  if (match[4] !== undefined) {
    prerelease = match[4].split(".");
    if (prerelease.some((part) => part.length === 0)) return undefined;
  }
  return { major, minor, patch, prerelease };
}

/**
 * Compares two semantic version strings numerically. Returns -1, 0, or 1,
 * and returns 0 when either string cannot be parsed so unparseable entries
 * never outrank a known bundled version.
 */
export function compareSemver(a: string, b: string): number {
  const left = parseSemver(a);
  const right = parseSemver(b);
  if (!left || !right) return 0;
  for (const [x, y] of [
    [left.major, right.major],
    [left.minor, right.minor],
    [left.patch, right.patch],
  ] as const) {
    if (x !== y) return x < y ? -1 : 1;
  }
  const leftHasPre = left.prerelease.length > 0;
  const rightHasPre = right.prerelease.length > 0;
  if (!leftHasPre && !rightHasPre) return 0;
  if (!leftHasPre) return 1;
  if (!rightHasPre) return -1;
  const count = Math.min(left.prerelease.length, right.prerelease.length);
  for (let i = 0; i < count; i++) {
    const partA = left.prerelease[i]!;
    const partB = right.prerelease[i]!;
    if (partA === partB) continue;
    const numA = DIGITS_PATTERN.test(partA);
    const numB = DIGITS_PATTERN.test(partB);
    if (numA && numB) {
      const diff = Number(partA) - Number(partB);
      if (diff !== 0) return diff < 0 ? -1 : 1;
      continue;
    }
    if (numA !== numB) return numA ? -1 : 1;
    return partA < partB ? -1 : 1;
  }
  if (left.prerelease.length !== right.prerelease.length) {
    return left.prerelease.length < right.prerelease.length ? -1 : 1;
  }
  return 0;
}

/**
 * Extracts the first semantic version token from CLI `--version` output
 * (for example `"codex-cli 0.168.0"` -> `"0.168.0"`).
 */
export function extractSemver(raw: string): string | undefined {
  const match = EMBEDDED_SEMVER_PATTERN.exec(raw);
  if (!match?.[1]) return undefined;
  return parseSemver(match[1]) ? match[1] : undefined;
}

/**
 * Reports whether `observed` contains a valid semantic version greater than
 * or equal to a valid `baseline` semantic version. Returns false when either
 * input cannot be parsed.
 */
export function semverAtLeast(
  observed: string | undefined,
  baseline: string,
): boolean {
  if (!observed) return false;
  const extracted = extractSemver(observed);
  if (!extracted || !parseSemver(baseline)) return false;
  return compareSemver(extracted, baseline) >= 0;
}
