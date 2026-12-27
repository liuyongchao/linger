// Shared capability URL validator for TeamHub Document preview links
// (`/v0/document-previews/<token>/<path>`), used across Desktop and Web so
// renderer eligibility and host enforcement share one contract.

export const DOCUMENT_PREVIEW_PATH_PREFIX = "/v0/document-previews/";
export const MAX_DOCUMENT_PREVIEW_URL_LENGTH = 8192;

const RESIDUAL_PERCENT_ENCODING = /%[0-9a-fA-F]{2}/;

export interface ParsedDocumentPreviewUrl {
  readonly href: string;
  readonly origin: string;
  readonly token: string;
  readonly sessionRoot: string;
  readonly canonicalPath: string;
  readonly leafFilename: string;
}

/**
 * Parses and validates an HTTP(S) TeamHub Document preview capability URL
 * without embedded credentials. Aligns with TeamHub's `canonicalRequestPath`:
 * accepts canonical paths (both slash-delimited `site/index.html` and
 * single-encoded `site%2Findex.html`), rejects traversal (`.`, `..`), empty
 * segments (`//`), backslashes, null bytes, and double-encoded percent residue.
 */
export function parseDocumentPreviewUrl(
  rawUrl: unknown,
): ParsedDocumentPreviewUrl | null {
  if (
    typeof rawUrl !== "string" ||
    rawUrl.length === 0 ||
    rawUrl.length > MAX_DOCUMENT_PREVIEW_URL_LENGTH
  ) {
    return null;
  }
  let parsed: URL;
  try {
    parsed = new URL(rawUrl);
  } catch {
    return null;
  }
  if (
    (parsed.protocol !== "http:" && parsed.protocol !== "https:") ||
    parsed.username ||
    parsed.password
  ) {
    return null;
  }
  if (!parsed.pathname.startsWith(DOCUMENT_PREVIEW_PATH_PREFIX)) {
    return null;
  }
  const rest = parsed.pathname.slice(DOCUMENT_PREVIEW_PATH_PREFIX.length);
  const slashIndex = rest.indexOf("/");
  if (slashIndex <= 0 || slashIndex === rest.length - 1) {
    return null;
  }
  const token = rest.slice(0, slashIndex);
  const pathAfterToken = rest.slice(slashIndex + 1);
  const rawSegments = pathAfterToken.split("/");
  if (rawSegments.some((segment) => segment.length === 0)) {
    return null;
  }

  const decodedParts: string[] = [];
  for (const rawSegment of rawSegments) {
    let decoded: string;
    try {
      decoded = decodeURIComponent(rawSegment);
    } catch {
      return null;
    }
    if (
      !decoded ||
      decoded.includes("\0") ||
      decoded.includes("\\") ||
      RESIDUAL_PERCENT_ENCODING.test(decoded)
    ) {
      return null;
    }
    decodedParts.push(decoded);
  }

  const canonicalPath = decodedParts.join("/");
  const canonicalSegments = canonicalPath.split("/");
  if (
    canonicalSegments.some(
      (segment) => segment.length === 0 || segment === "." || segment === "..",
    )
  ) {
    return null;
  }

  const leafFilename = canonicalSegments[canonicalSegments.length - 1]!;
  const sessionRoot = `${parsed.origin}${DOCUMENT_PREVIEW_PATH_PREFIX}${token}/`;

  return {
    href: parsed.href,
    origin: parsed.origin,
    token,
    sessionRoot,
    canonicalPath,
    leafFilename,
  };
}
