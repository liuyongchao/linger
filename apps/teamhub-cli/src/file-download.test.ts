import { createHash } from "node:crypto";
import { createReadStream } from "node:fs";
import {
  mkdtemp,
  readFile,
  readdir,
  realpath,
  rm,
  stat,
  writeFile,
} from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import { afterEach, expect, it, vi } from "vitest";
import { executeFileCommand } from "./file-executor.js";
import { createTeamHubClient } from "./http-client.js";

const roots: string[] = [];
afterEach(async () => {
  for (const root of roots.splice(0))
    await rm(root, { recursive: true, force: true, maxRetries: 10 });
});

async function fixture(name = "attachment.bin") {
  const root = await realpath(
    await mkdtemp(path.join(tmpdir(), "teamhub-download-")),
  );
  roots.push(root);
  const target = path.join(root, name);
  const fetcher = vi.fn<typeof fetch>();
  const client = createTeamHubClient(
    {
      url: "https://teamhub.example",
      token: "th_agent_fixture",
      identityKey: "download-test-agent",
    },
    { fetch: fetcher },
  );
  const emit = vi.fn<(result: Record<string, unknown>) => Promise<void>>(
    async () => {},
  );
  const get = (raw = true) =>
    executeFileCommand(
      {
        route: "docs/get",
        body: { name: "document_attachment", target_path: target, raw },
      },
      client,
      emit,
    );
  const headers = (sha256: string, length: number) => ({
    "x-content-sha256": sha256,
    "x-document-version-id": "version_attachment",
    "x-document-read-only": "false",
    "x-document-filename": Buffer.from(name).toString("base64url"),
    "content-length": String(length),
  });
  return { root, target, fetcher, get, headers, emit };
}

it("saves one original file above 50 MiB, refreshes it and protects local edits", async () => {
  const f = await fixture();
  const chunk = Buffer.alloc(1024 * 1024, 0x83);
  const count = 51;
  const size = count * chunk.length;
  const hash = createHash("sha256");
  for (let i = 0; i < count; i++) hash.update(chunk);
  const sha256 = hash.digest("hex");
  f.fetcher.mockImplementation(async () => {
    let remaining = count;
    const body = new ReadableStream<Uint8Array>({
      pull(controller) {
        if (remaining-- > 0) controller.enqueue(chunk);
        else controller.close();
      },
    });
    return new Response(body, { headers: f.headers(sha256, size) });
  });
  await f.get();
  expect((await stat(f.target)).size).toBe(size);
  const saved = createHash("sha256");
  for await (const bytes of createReadStream(f.target)) saved.update(bytes);
  expect(saved.digest("hex")).toBe(sha256);
  expect(f.emit).toHaveBeenCalledWith({
    status: "downloaded",
    document_id: "document_attachment",
    version_id: "version_attachment",
    file_path: f.target,
    name: "attachment.bin",
  });
  await f.get(false);
  expect((await stat(f.target)).size).toBe(size);
  await writeFile(f.target, "edited");
  await expect(f.get()).rejects.toMatchObject({ code: "file_exists" });
  expect(f.fetcher).toHaveBeenCalledTimes(2);
  expect(await readFile(f.target, "utf8")).toBe("edited");
  expect((await readdir(f.root)).sort()).toEqual([
    ".teamhub",
    "attachment.bin",
  ]);
}, 30_000);

it.each([
  ["false", 1024 ** 3 + 1],
  ["true", 50 * 1024 ** 2 + 1],
] as const)(
  "rejects an oversized download before reading it (read-only %s)",
  async (readOnly, length) => {
    const f = await fixture();
    const pull = vi.fn(
      (controller: ReadableStreamDefaultController<Uint8Array>) =>
        controller.close(),
    );
    const body = new ReadableStream<Uint8Array>({ pull }, { highWaterMark: 0 });
    f.fetcher.mockResolvedValueOnce(
      new Response(body, {
        headers: {
          ...f.headers(createHash("sha256").digest("hex"), length),
          "x-document-read-only": readOnly,
        },
      }),
    );
    await expect(f.get()).rejects.toMatchObject({ code: "invalid_response" });
    expect(pull).not.toHaveBeenCalled();
    expect(f.emit).not.toHaveBeenCalled();
    await expect(stat(f.target)).rejects.toMatchObject({ code: "ENOENT" });
  },
);

it("rejects a partial response even if the digest matches the returned range", async () => {
  const f = await fixture();
  f.fetcher.mockResolvedValueOnce(
    new Response("abc", {
      status: 206,
      headers: {
        ...f.headers(createHash("sha256").update("abc").digest("hex"), 3),
        "content-range": "bytes 0-2/20",
      },
    }),
  );
  await expect(f.get()).rejects.toMatchObject({ code: "invalid_response" });
  await expect(stat(f.target)).rejects.toMatchObject({ code: "ENOENT" });
});

it("discards interrupted, corrupt and wrong-length downloads before replacing a clean copy", async () => {
  const f = await fixture("report.md");
  const sha = (value: string) =>
    createHash("sha256").update(value).digest("hex");
  f.fetcher.mockResolvedValueOnce(
    new Response("old", { headers: f.headers(sha("old"), 3) }),
  );
  await f.get();
  const interrupted = new ReadableStream<Uint8Array>({
    start(controller) {
      controller.enqueue(Buffer.from("new"));
    },
    pull(controller) {
      controller.error(new Error("socket closed"));
    },
  });
  f.fetcher.mockResolvedValueOnce(
    new Response(interrupted, { headers: f.headers(sha("new"), 3) }),
  );
  await expect(f.get()).rejects.toMatchObject({ code: "connection_failed" });
  for (const headers of [
    f.headers(sha("bad"), 3),
    f.headers(sha("new"), 2),
    f.headers(sha("new"), 4),
  ]) {
    f.fetcher.mockResolvedValueOnce(new Response("new", { headers }));
    await expect(f.get()).rejects.toMatchObject({ code: "invalid_response" });
  }
  expect(await readFile(f.target, "utf8")).toBe("old");
  expect((await readdir(f.root)).sort()).toEqual([".teamhub", "report.md"]);
  expect(f.emit).toHaveBeenCalledTimes(1);
}, 30_000);
