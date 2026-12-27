export type UpdateFailurePhase = "check" | "install";

export type UpdateFailureCode = "network" | "server" | "unknown";

const NETWORK_ERROR_CODES = new Set<string>([
  "EAI_AGAIN",
  "ECONNABORTED",
  "ECONNREFUSED",
  "ECONNRESET",
  "EHOSTDOWN",
  "EHOSTUNREACH",
  "ENETDOWN",
  "ENETRESET",
  "ENETUNREACH",
  "ENOTFOUND",
  "EPIPE",
  "ETIMEDOUT",
  "UND_ERR_CONNECT_TIMEOUT",
  "UND_ERR_HEADERS_TIMEOUT",
  "UND_ERR_BODY_TIMEOUT",
  "UND_ERR_SOCKET",
]);

/** Structured HTTP failure thrown at an updater request boundary. */
export class UpdateHttpError extends Error {
  readonly status: number;
  readonly failureCode: UpdateFailureCode = "server";

  constructor(message: string, status: number, options?: ErrorOptions) {
    super(message, options);
    this.name = "UpdateHttpError";
    this.status = status;
  }
}

/** Structured transport/timeout failure thrown at an updater request boundary. */
export class UpdateNetworkError extends Error {
  readonly failureCode: UpdateFailureCode = "network";

  constructor(message: string, options?: ErrorOptions) {
    super(message, options);
    this.name = "UpdateNetworkError";
  }
}

function isStructuredFailureCode(value: unknown): value is UpdateFailureCode {
  return value === "network" || value === "server" || value === "unknown";
}

// Electron's net.fetch rejects with `Error("net::ERR_...")` without a Node
// errno `.code`. Restrict matching strictly to that exact Chromium error token
// rather than parsing arbitrary English prose or URL pathnames.
const ELECTRON_NET_ERROR = /^net::ERR_[A-Z0-9_]+$/;

const FETCH_ERROR_CODE = Symbol("linger.updateFailureCode");

/**
 * Tags transport-layer `TypeError` rejections thrown at a `fetch(...)` boundary
 * with a structured `"network"` failure code while preserving the original
 * `TypeError` instance and diagnostic string (`TypeError: fetch failed`) so
 * unrelated `TypeError`s (for example malformed feed URLs in `new URL(...)`)
 * stay generic `"unknown"` errors.
 */
export function wrapFetchError(error: unknown): Error {
  if (error instanceof TypeError) {
    (error as TypeError & { [FETCH_ERROR_CODE]?: UpdateFailureCode })[
      FETCH_ERROR_CODE
    ] = "network";
    return error;
  }
  return error instanceof Error ? error : new Error(String(error));
}

/**
 * Classifies an updater error using structured request-boundary metadata
 * (`failureCode`, tagged fetch `TypeError`, HTTP `status`, Node/undici network
 * `.code`, `TimeoutError` / `AbortError`, or Chromium `net::ERR_*` rejection)
 * without regex-parsing arbitrary English prose or URL paths.
 */
export function classifyUpdateError(error: unknown): UpdateFailureCode {
  let current: unknown = error;
  for (
    let depth = 0;
    depth < 4 && current !== undefined && current !== null;
    depth++
  ) {
    if (typeof current === "object") {
      const record = current as {
        [FETCH_ERROR_CODE]?: unknown;
        failureCode?: unknown;
        status?: unknown;
        code?: unknown;
        name?: unknown;
        message?: unknown;
        cause?: unknown;
      };
      if (isStructuredFailureCode(record[FETCH_ERROR_CODE])) {
        return record[FETCH_ERROR_CODE];
      }
      if (isStructuredFailureCode(record.failureCode)) {
        return record.failureCode;
      }
      if (typeof record.status === "number" && record.status >= 400) {
        return "server";
      }
      if (
        typeof record.code === "string" &&
        NETWORK_ERROR_CODES.has(record.code)
      ) {
        return "network";
      }
      if (record.name === "TimeoutError" || record.name === "AbortError") {
        return "network";
      }
      if (
        typeof record.message === "string" &&
        ELECTRON_NET_ERROR.test(record.message.trim())
      ) {
        return "network";
      }
      current = record.cause;
      continue;
    }
    break;
  }
  return "unknown";
}
