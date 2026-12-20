import { createHash } from "node:crypto";
import {
  CONTEXT_FILE_MAX_BYTES,
  ORIGINAL_FILE_MAX_BYTES,
} from "./files/host-file-reader.js";
import type {
  TeamHubFileBackend,
  TeamHubFileStream,
} from "./files/teamhub-working-copies.js";
import { CliError } from "./errors.js";
import {
  readBounded,
  responseChunks,
  teamHubData,
  transferTimeout,
  type TeamHubHttpClient,
} from "./http-client.js";
import { displayText } from "./display-text.js";

const root = "/api/agent/v1/files";
const invalid = () =>
  new CliError("invalid_response", "TeamHub returned invalid file metadata.");
const record = (value: unknown): value is Record<string, unknown> =>
  value !== null && typeof value === "object" && !Array.isArray(value);
function query(values: Record<string, unknown>): string {
  const params = new URLSearchParams();
  for (const [key, value] of Object.entries(values))
    if (value !== undefined) params.set(key, displayText(value));
  return params.size ? `?${params.toString()}` : "";
}

function verifiedStream(
  response: Response,
  sha256: string,
  length: number | null,
  idle: ReturnType<typeof transferTimeout>,
): TeamHubFileStream {
  idle.refresh();
  return {
    close: idle.close,
    async *chunks(signal) {
      const hash = createHash("sha256");
      let size = 0;
      signal.throwIfAborted();
      signal.addEventListener("abort", idle.close, { once: true });
      try {
        for await (const chunk of responseChunks(
          response,
          ORIGINAL_FILE_MAX_BYTES,
        )) {
          signal.throwIfAborted();
          size += chunk.byteLength;
          if (length !== null && size > length) throw invalid();
          idle.refresh();
          hash.update(chunk);
          yield chunk;
        }
        if (
          (length !== null && size !== length) ||
          hash.digest("hex") !== sha256
        )
          throw invalid();
      } finally {
        signal.removeEventListener("abort", idle.close);
      }
    },
  };
}

export function createFileBackend(
  client: TeamHubHttpClient,
): TeamHubFileBackend & {
  list(options?: {
    sharedWithMe?: boolean;
  }): Promise<Record<string, unknown>[]>;
} {
  const list = async (options: { sharedWithMe?: boolean } = {}) => {
    const files: Record<string, unknown>[] = [];
    let after = "";
    for (;;) {
      const result = await teamHubData(
        client.api.GET("/api/agent/v1/files", {
          params: {
            query: {
              after_id: after,
              limit: 100,
              ...(options.sharedWithMe ? { shared_with_me: true } : {}),
            },
          },
        }),
      );
      if (!Array.isArray(result.files)) throw invalid();
      for (const file of result.files) {
        if (
          !record(file) ||
          typeof file.document_id !== "string" ||
          file.document_id <= after ||
          typeof file.name !== "string"
        )
          throw invalid();
        files.push(file);
        after = file.document_id;
      }
      if (result.files.length < 100) return files;
    }
  };
  return {
    list,
    async download(name, selectedFormat, raw) {
      let documentId = /^document_[A-Za-z0-9_-]+$/.test(name)
        ? name
        : undefined;
      if (!documentId) {
        const matches = (await list()).filter((file) => file.name === name);
        if (matches.length === 0)
          throw new CliError(
            "not_found",
            "No readable file matches that name.",
          );
        if (matches.length > 1)
          throw new CliError(
            "target_ambiguous",
            "Multiple readable Documents match that name. Retry with a Document ID.",
            { candidates: matches.map((file) => file.document_id) },
          );
        documentId = matches[0]!.document_id as string;
      }
      const idle = transferTimeout();
      try {
        const response = await client.request(
          `${root}/${encodeURIComponent(documentId)}/content${query({ format: selectedFormat })}`,
          {
            method: "GET",
            headers: { "accept-encoding": "identity" },
            signal: idle.signal,
          },
        );
        if (response.status === 202)
          throw new CliError(
            "projection_pending",
            "Current Document content is being prepared; retry shortly.",
          );
        if (response.status !== 200) throw invalid();
        const sha256 = response.headers.get("x-content-sha256") ?? "";
        const versionId = response.headers.get("x-document-version-id") ?? "";
        const encodedName = response.headers.get("x-document-filename") ?? "";
        const filename = Buffer.from(encodedName, "base64url").toString("utf8");
        const readOnly = response.headers.get("x-document-read-only");
        if (
          !versionId ||
          !filename ||
          /[/\\\0]/u.test(filename) ||
          Buffer.from(filename).toString("base64url") !== encodedName ||
          !["true", "false"].includes(readOnly ?? "") ||
          !/^[0-9a-f]{64}$/.test(sha256)
        )
          throw invalid();
        const metadata = {
          documentId,
          versionId,
          name: filename,
          sha256,
          readOnly: readOnly === "true",
        };
        const original =
          !metadata.readOnly &&
          (selectedFormat === undefined || selectedFormat === "markdown") &&
          (raw || !/\.(md|markdown)$/iu.test(filename));
        const limit = original
          ? ORIGINAL_FILE_MAX_BYTES
          : CONTEXT_FILE_MAX_BYTES;
        // Fetch decodes compressed bodies, whose wire length differs from the file.
        const encoding = response.headers.get("content-encoding");
        const header =
          !encoding || encoding === "identity"
            ? response.headers.get("content-length")
            : null;
        const length = header === null ? null : Number(header);
        if (
          header !== null &&
          (!/^\d+$/.test(header) || Number(header) > limit)
        )
          throw invalid();
        if (original)
          return {
            ...metadata,
            content: verifiedStream(response, sha256, length, idle),
          };
        const content = await readBounded(response, limit);
        if (
          (length !== null && content.byteLength !== length) ||
          createHash("sha256").update(content).digest("hex") !== sha256
        )
          throw invalid();
        idle.close();
        return { ...metadata, content };
      } catch (error) {
        idle.close();
        throw error;
      }
    },
    async replace(input) {
      let response: Response;
      try {
        response = await client.request(
          `${root}/${encodeURIComponent(input.documentId)}/body${query({ base_revision_id: input.baseVersionId, operation_id: input.operationId, format: input.format })}`,
          {
            method: "POST",
            headers: {
              "content-type": "application/octet-stream",
              "x-teamhub-operation-id": input.operationId,
            },
            body: new Blob([Uint8Array.from(input.content)]),
          },
        );
      } catch (error) {
        // The Operation ID comes from the file, not from --operation-id.
        if (error instanceof CliError && error.code === "outcome_unknown")
          throw new CliError(
            "outcome_unknown",
            "The replacement outcome is unknown. Run the same command again without editing the file: TeamHub returns the original result instead of replacing twice.",
            error.details,
          );
        throw error;
      }
      const result: unknown = await response.json();
      if (
        !record(result) ||
        result.document_id !== input.documentId ||
        typeof result.revision_id !== "string" ||
        typeof result.history_entry_id !== "string" ||
        result.sha256 !== input.sha256
      )
        throw invalid();
      return {
        documentId: input.documentId,
        versionId: result.revision_id,
        historyEntryId: result.history_entry_id,
        name: input.name,
        readOnly: true,
        format: input.format,
        sha256: input.sha256,
        unchanged: false,
      };
    },
  };
}
