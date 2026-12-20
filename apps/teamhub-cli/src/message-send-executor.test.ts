import { createHash } from "node:crypto";
import {
  mkdtemp,
  realpath,
  rm,
  symlink,
  writeFile,
  mkdir,
  link,
  open,
  readdir,
  truncate,
} from "node:fs/promises";
import type { FileHandle } from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { afterEach, describe, expect, it, vi } from "vitest";
import { executeMessageSend } from "./message-send-executor.js";
import { createTeamHubClient, type TeamHubHttpClient } from "./http-client.js";
import { displayText } from "./display-text.js";
import { TeamHubWorkingCopies } from "./files/teamhub-working-copies.js";
import {
  createHostTeamHubWorkingCopyStateFiles,
  createHostTeamHubWorkspaceFiles,
} from "./files/teamhub-workspace-files.js";

const roots: string[] = [];
async function root() {
  const value = await realpath(
    await mkdtemp(path.join(os.tmpdir(), "teamhub-send-")),
  );
  roots.push(value);
  return value;
}
afterEach(async () => {
  await Promise.all(
    roots.splice(0).map((value) => rm(value, { recursive: true, force: true })),
  );
});
function client(
  fetcher: (body: FormData, largestChunk: number) => Promise<Response>,
): TeamHubHttpClient {
  return {
    config: {
      url: "https://example.test",
      token: "secret",
      identityKey: "test-identity",
      identity: { tenantId: "tenant", agentId: "agent" },
    },
    request: async (_endpoint, options) => {
      const body = options?.body;
      if (body instanceof FormData) return fetcher(body, 0);
      if (typeof body !== "function")
        throw new Error("Expected multipart body");
      let largestChunk = 0;
      const measured = body().pipeThrough(
        new TransformStream<Uint8Array, Uint8Array>({
          transform(chunk, controller) {
            largestChunk = Math.max(largestChunk, chunk.byteLength);
            controller.enqueue(chunk);
          },
        }),
      );
      const form = await new Response(measured, {
        headers: options?.headers,
      }).formData();
      return fetcher(form, largestChunk);
    },
    get api(): TeamHubHttpClient["api"] {
      throw Error("unexpected JSON request");
    },
  };
}
function result(body: FormData) {
  const metadata = JSON.parse(displayText(body.get("metadata")));
  return Response.json({
    accepted: true,
    target: { type: "room", id: "room_example" },
    inbox_id: "room_example",
    message_id: "message_example",
    resources: metadata.segments.map((_: unknown, index: number) => ({
      kind: "document",
      segment_index: index,
      status: "published",
      document_id: `document_${index}`,
      version_id: `version_${index}`,
      name: "report.pdf",
    })),
    duplicate_request: false,
  });
}
describe("atomic message resource execution", () => {
  it.each(["movie.mp4", "large.md"])(
    "streams %s above 50 MiB as one unchanged file",
    async (filename) => {
      const cwd = await root();
      const source = path.join(cwd, filename);
      const mib = 1024 * 1024;
      const size = 50 * mib + 1;
      const prefix = Buffer.from([0xff]);
      await writeFile(source, prefix);
      await truncate(source, size);
      const expected = createHash("sha256").update(prefix);
      const zeros = Buffer.alloc(mib);
      for (let i = 0; i < 50; i++) expected.update(zeros);
      const sha256 = expected.digest("hex");
      const transport = client(async (body, largestChunk) => {
        expect(JSON.parse(displayText(body.get("metadata")))).toMatchObject({
          segments: [{ type: "document", mode: "file", upload_id: "upload_0" }],
          uploads: [
            { filename, upload_id: "upload_0", size_bytes: size, sha256 },
          ],
        });
        const files = body.getAll("file");
        expect(files).toHaveLength(1);
        const file = files[0];
        if (!(file instanceof File)) throw Error("Missing file part");
        expect(file.name).toBe("upload_0");
        expect(file.size).toBe(size);
        const received = createHash("sha256");
        for await (const chunk of file.stream()) {
          received.update(chunk);
        }
        expect(largestChunk).toBeGreaterThan(0);
        expect(largestChunk).toBeLessThanOrEqual(mib);
        expect(received.digest("hex")).toBe(sha256);
        return result(body);
      });
      await executeMessageSend(
        {
          inbox_id: "room_example",
          message_segments: [{ type: "document", "content-path": filename }],
        },
        { client: transport, cwd, stateRoot: cwd, operationId: "large-file" },
      );
    },
  );
  it("bundles images in small Markdown unless the segment requests original bytes", async () => {
    const cwd = await root();
    const markdown = "![diagram](diagram.png)\n";
    const png =
      "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+aX1cAAAAASUVORK5CYII=";
    await writeFile(path.join(cwd, "report.md"), markdown);
    await writeFile(path.join(cwd, "diagram.png"), Buffer.from(png, "base64"));
    const transport = client(async (body) => {
      const [bundled, original] = body.getAll("file");
      expect(await new Response(bundled).text()).toContain(
        `data:image/png;base64,${png}`,
      );
      expect(await new Response(original).text()).toBe(markdown);
      return result(body);
    });
    const document = { type: "document", "content-path": "report.md" };
    await executeMessageSend(
      {
        inbox_id: "room_example",
        message_segments: [document, { ...document, mode: "file" }],
      },
      { client: transport, cwd, stateRoot: cwd, operationId: "small-markdown" },
    );
  });
  it("stops a partial upload on retry and on early rejection", async () => {
    const cwd = await root();
    await writeFile(path.join(cwd, "movie.mp4"), Buffer.alloc(1024 * 1024));
    const readers: ReadableStreamDefaultReader<Uint8Array>[] = [];
    const transport = createTeamHubClient(
      { url: "https://example.test", token: "fixture", identityKey: "test" },
      {
        sleep: async () => undefined,
        fetch: async (url, options) => {
          const reader = new Request(url, options).body!.getReader();
          if (readers.length)
            expect((await readers[0]!.read()).done).toBe(true);
          readers.push(reader);
          const header = await reader.read();
          expect(new TextDecoder().decode(header.value)).toContain(
            'name="metadata"',
          );
          const first = await reader.read();
          expect(first.value?.byteLength).toBe(64 * 1024);
          return readers.length === 1
            ? Response.json(
                { error: { code: "service_upgrading" } },
                { status: 503 },
              )
            : Response.json(
                { error: { code: "payload_too_large" } },
                { status: 413 },
              );
        },
      },
    );
    await expect(
      executeMessageSend(
        {
          inbox_id: "room_example",
          message_segments: [{ type: "document", "content-path": "movie.mp4" }],
        },
        {
          client: transport,
          cwd,
          stateRoot: cwd,
          operationId: "early-response",
        },
      ),
    ).rejects.toMatchObject({ code: "payload_too_large" });
    expect(readers).toHaveLength(2);
    expect((await readers[1]!.read()).done).toBe(true);
  });
  it("replays the multipart files and operation ID after an upgrade fence", async () => {
    const cwd = await root();
    await writeFile(path.join(cwd, "one.bin"), "first");
    await writeFile(path.join(cwd, "two.md"), "second");
    const attempts: unknown[] = [];
    const transport = createTeamHubClient(
      { url: "https://example.test", token: "fixture", identityKey: "test" },
      {
        sleep: async () => undefined,
        fetch: async (url, options) => {
          expect(options?.body).toBeInstanceOf(ReadableStream);
          const request = new Request(url, options);
          const raw = await request.clone().arrayBuffer();
          expect(request.headers.get("content-length")).toBe(
            String(raw.byteLength),
          );
          const body = await request.formData();
          attempts.push({
            operationId: request.headers.get("x-teamhub-operation-id"),
            files: await Promise.all(
              body
                .getAll("file")
                .map(async (file) =>
                  typeof file === "string"
                    ? file
                    : [file.name, await file.text()],
                ),
            ),
          });
          return attempts.length === 1
            ? Response.json(
                { error: { code: "service_upgrading" } },
                { status: 503 },
              )
            : result(body);
        },
      },
    );
    await executeMessageSend(
      {
        inbox_id: "room_example",
        message_segments: [
          { type: "document", "content-path": "one.bin" },
          { type: "document", "content-path": "two.md", mode: "file" },
        ],
      },
      { client: transport, cwd, stateRoot: cwd, operationId: "retry-files" },
    );
    const expected = {
      operationId: "retry-files",
      files: [
        ["upload_0", "first"],
        ["upload_1", "second"],
      ],
    };
    expect(attempts).toEqual([expected, expected]);
  });
  it("rejects a single original over 1 GiB before sending", async () => {
    const cwd = await root();
    const source = path.join(cwd, "over.bin");
    await writeFile(source, "");
    await truncate(source, 1024 ** 3 + 1);
    const fetcher = vi.fn(result);
    const transport = client(async (body) => fetcher(body));
    await expect(
      executeMessageSend(
        {
          inbox_id: "room_example",
          message_segments: [{ type: "document", "content-path": "over.bin" }],
        },
        { client: transport, cwd, stateRoot: cwd, operationId: "oversize" },
      ),
    ).rejects.toThrow(/limit/iu);
    expect(fetcher).not.toHaveBeenCalled();
  });
  it("counts every uploaded part toward one 1 GiB message limit", async () => {
    const cwd = await root();
    await writeFile(path.join(cwd, "preview.html"), "<b>1</b>");
    const movie = path.join(cwd, "movie.mp4");
    await writeFile(movie, "");
    await truncate(movie, 1024 ** 3 - 7);
    const fetcher = vi.fn(result);
    await expect(
      executeMessageSend(
        {
          inbox_id: "room_example",
          message_segments: [
            {
              type: "fragment",
              title: "Preview",
              "content-path": "preview.html",
            },
            { type: "document", "content-path": "movie.mp4" },
          ],
        },
        {
          client: client(async (form) => fetcher(form)),
          cwd,
          stateRoot: cwd,
          operationId: "oversize-message",
        },
      ),
    ).rejects.toMatchObject({
      code: "invalid_input",
      message: expect.stringContaining("1 GiB per message"),
    });
    expect(fetcher).not.toHaveBeenCalled();
  });
  it("still bounds native documents, tree files and fragments before sending", async () => {
    const cwd = await root();
    await mkdir(path.join(cwd, "site"));
    const source = path.join(cwd, "site", "large.md");
    await writeFile(source, "large");
    await truncate(source, 50 * 1024 * 1024 + 1);
    const fetcher = vi.fn(result);
    const transport = client(async (body) => fetcher(body));
    for (const segment of [
      { type: "document", "content-path": "site/large.md", mode: "document" },
      { type: "document", "content-path": "site", mode: "tree" },
      { type: "fragment", "content-path": "site/large.md", title: "Large" },
    ])
      await expect(
        executeMessageSend(
          { inbox_id: "room_example", message_segments: [segment] },
          { client: transport, cwd, stateRoot: cwd, operationId: "bounded" },
        ),
      ).rejects.toThrow(/limit/iu);
    expect(fetcher).not.toHaveBeenCalled();
  });
  it("retains the operation ID when a successful message response is unreadable", async () => {
    const cwd = await root();
    const fetcher = vi
      .fn<typeof fetch>()
      .mockResolvedValue(new Response('{"accepted":', { status: 201 }));
    const transport = createTeamHubClient(
      {
        url: "https://example.test",
        token: "th_agent_fixture",
        identityKey: "test-identity",
      },
      { fetch: fetcher },
    );
    await expect(
      executeMessageSend(
        {
          inbox_id: "room_example",
          message_segments: [{ type: "text", content: "On it" }],
        },
        {
          client: transport,
          cwd,
          stateRoot: cwd,
          operationId: "operation-reply",
          target: { type: "room", id: "room_example" },
        },
      ),
    ).rejects.toMatchObject({
      code: "outcome_unknown",
      details: { operation_id: "operation-reply" },
    });
    expect(fetcher).toHaveBeenCalledTimes(1);
    expect(
      new Headers(fetcher.mock.calls[0]![1]!.headers).get(
        "x-teamhub-operation-id",
      ),
    ).toBe("operation-reply");
  });
  it("sends the continuation declaration only when declared and one invocation per operation", async () => {
    const cwd = await root();
    const observed: unknown[] = [];
    const invocations: string[] = [];
    const transport = client(async (body) => {
      const metadata = JSON.parse(body.get("metadata") as string);
      observed.push(
        Object.hasOwn(metadata, "continues") ? metadata.continues : "absent",
      );
      invocations.push(metadata.invocation_id);
      return Response.json({
        accepted: true,
        target: { type: "room", id: "room_example" },
        inbox_id: "room_example",
        message_id: "message_example",
        resources: [],
        duplicate_request: false,
      });
    });
    const send = (continues: boolean, operationId: string) =>
      executeMessageSend(
        {
          inbox_id: "room_example",
          message_segments: [{ type: "text", content: "On it" }],
          ...(continues ? { continues: true } : {}),
        },
        {
          client: transport,
          cwd,
          stateRoot: cwd,
          operationId,
          target: { type: "room", id: "room_example" },
        },
      );
    await send(true, "operation_ack");
    await send(true, "operation_ack");
    await send(false, "operation_final");
    expect(observed).toEqual([true, true, "absent"]);
    // TeamHub deduplicates by invocation: a retry of one operation repeats
    // it, and a second send in the same Run is a separate operation.
    expect(invocations[1]).toBe(invocations[0]);
    expect(invocations[2]).not.toBe(invocations[0]);
  });

  it("does not submit resources when a hardlink appears after the initial file check", async () => {
    const cwd = await root();
    const source = path.join(cwd, "report.pdf");
    await writeFile(source, "private alias fixture");
    const probe = await open(source, "r");
    const inode = (await probe.stat({ bigint: true })).ino;
    const prototype = Object.getPrototypeOf(probe) as {
      stat: FileHandle["stat"];
    };
    await probe.close();
    const original = prototype.stat;
    let linked = false;
    prototype.stat = async function (this: FileHandle, ...args: unknown[]) {
      const metadata = await Reflect.apply(original, this, args);
      if (!linked && metadata.ino === inode) {
        linked = true;
        await link(source, path.join(cwd, "alias.pdf"));
        return Reflect.apply(original, this, args);
      }
      return metadata;
    } as FileHandle["stat"];
    let submissions = 0;
    const transport = client(async (body) => {
      submissions += 1;
      return result(body);
    });
    try {
      await expect(
        executeMessageSend(
          {
            inbox_id: "room_example",
            message_segments: [
              { type: "document", "content-path": "report.pdf", mode: "file" },
            ],
          },
          {
            client: transport,
            cwd,
            stateRoot: cwd,
            operationId: "hardlink-race",
            target: { type: "room", id: "room_example" },
          },
        ),
      ).rejects.toThrow(/alias|hard.?link/i);
      expect(linked).toBe(true);
      expect(submissions).toBe(0);
    } finally {
      prototype.stat = original;
    }
  });
  it("publishes files under a projected workspace directory without allowing private directory aliases", async () => {
    const cwd = await root();
    const shared = await root();
    await mkdir(path.join(shared, "room"));
    await writeFile(path.join(shared, "room", "report.md"), "projected report");
    await symlink(shared, path.join(cwd, "playground"), "junction");
    const payloads: string[] = [];
    const transport = client(async (body) => {
      payloads.push(await new Response(body.get("file")).text());
      return result(body);
    });
    const context = {
      client: transport,
      cwd,
      stateRoot: cwd,
      operationId: "projected-report",
      target: { type: "room", id: "room_example" },
    };
    await executeMessageSend(
      {
        inbox_id: "room_example",
        message_segments: [
          {
            type: "document",
            "content-path": "playground/room/report.md",
            mode: "file",
          },
        ],
      },
      context,
    );
    expect(payloads).toEqual(["projected report"]);

    await mkdir(path.join(shared, ".teamhub"));
    await writeFile(path.join(shared, ".teamhub", "secret.md"), "private");
    await symlink(
      path.join(shared, ".teamhub"),
      path.join(cwd, "public-alias"),
      "junction",
    );
    await expect(
      executeMessageSend(
        {
          inbox_id: "room_example",
          message_segments: [
            { type: "document", "content-path": "public-alias/secret.md" },
          ],
        },
        {
          ...context,
          operationId: "private-alias",
        },
      ),
    ).rejects.toThrow();
    expect(payloads).toEqual(["projected report"]);
  });
  it("keeps no local state: a retry rereads its files under the same invocation", async () => {
    const cwd = await root();
    await writeFile(path.join(cwd, "report.pdf"), "original");
    let calls = 0;
    const payloads: string[] = [];
    const invocations: string[] = [];
    const transport = client(async (body) => {
      calls++;
      payloads.push(await new Response(body.get("file")).text());
      invocations.push(
        JSON.parse(displayText(body.get("metadata"))).invocation_id,
      );
      if (calls === 1) throw Error("lost response");
      return result(body);
    });
    const input = {
      inbox_id: "room_example",
      message_segments: [{ type: "document", "content-path": "report.pdf" }],
    };
    const context = {
      client: transport,
      cwd,
      stateRoot: cwd,
      operationId: "operation-1",
      target: { type: "room", id: "room_example" },
    };
    await expect(executeMessageSend(input, context)).rejects.toThrow();
    await writeFile(path.join(cwd, "report.pdf"), "changed");
    await executeMessageSend(input, context);
    // The retry sends the file as it is now. TeamHub returns the first commit
    // only for identical input; changed bytes under the same ID get
    // idempotency_conflict.
    expect(payloads).toEqual(["original", "changed"]);
    expect(invocations[1]).toBe(invocations[0]);
    expect(await readdir(cwd)).toEqual(["report.pdf"]);
  });
  it("rejects every bad resource before any network side effect", async () => {
    const fixtureRoot = process.env.LINGER_TEST_WINDOWS_FILE_LINKS;
    if (process.platform === "win32" && !fixtureRoot)
      throw new Error("LINGER_TEST_WINDOWS_FILE_LINKS is required");
    const cwd =
      process.platform === "win32"
        ? path.join(fixtureRoot!, "message")
        : await root();
    if (process.platform !== "win32") {
      await writeFile(path.join(cwd, "valid.pdf"), "valid");
      await mkdir(path.join(cwd, ".teamhub"));
      await writeFile(path.join(cwd, ".teamhub", "private.pdf"), "secret");
      await symlink(
        path.join(cwd, ".teamhub", "private.pdf"),
        path.join(cwd, "alias.pdf"),
      );
    }
    let calls = 0;
    const transport = client(async (body) => {
      calls++;
      return result(body);
    });
    await expect(
      executeMessageSend(
        {
          inbox_id: "room_example",
          message_segments: [
            { type: "document", "content-path": "valid.pdf" },
            { type: "document", "content-path": "alias.pdf" },
          ],
        },
        {
          client: transport,
          cwd,
          stateRoot: cwd,
          operationId: "operation-2",
          target: { type: "room", id: "room_example" },
        },
      ),
    ).rejects.toThrow();
    expect(calls).toBe(0);
  });
  it("preserves directory bytes, empty directories and ordering in the atomic manifest", async () => {
    const cwd = await root();
    await mkdir(path.join(cwd, "site", "empty"), { recursive: true });
    await writeFile(path.join(cwd, "site", "index.html"), "<h1>Site</h1>");
    await writeFile(path.join(cwd, "site", "readme.md"), "raw ![x](image.png)");
    let observed: unknown;
    const transport = client(async (body) => {
      observed = JSON.parse(displayText(body.get("metadata")));
      return Response.json({
        accepted: true,
        target: { type: "room", id: "room_example" },
        inbox_id: "room_example",
        message_id: "message_example",
        resources: [
          {
            kind: "tree",
            segment_index: 0,
            status: "published",
            publication_group_id: "group",
            root_placement_path: "site",
            file_count: 2,
            directory_count: 2,
            total_bytes: Buffer.byteLength("<h1>Site</h1>raw ![x](image.png)"),
            documents: [
              {
                relative_path: "index.html",
                document_id: "document_index",
                document_version_id: "version_index",
              },
              {
                relative_path: "readme.md",
                document_id: "document_readme",
                document_version_id: "version_readme",
              },
            ],
          },
        ],
        duplicate_request: false,
      });
    });
    await executeMessageSend(
      {
        inbox_id: "room_example",
        message_segments: [
          { type: "document", "content-path": "site", mode: "tree" },
        ],
      },
      {
        client: transport,
        cwd,
        stateRoot: cwd,
        operationId: "operation-3",
        target: { type: "room", id: "room_example" },
      },
    );
    expect(observed).toMatchObject({
      segments: [
        {
          type: "document",
          mode: "tree",
          root_name: "site",
          entries: [
            { kind: "directory", relative_path: "empty" },
            { kind: "file", relative_path: "index.html" },
            { kind: "file", relative_path: "readme.md" },
          ],
        },
      ],
    });
  });

  const specialMarkdownFilenames = [
    "Sprint 12.md",
    "Sprint #12.md",
    "Progress 50%.md",
    "#12.md",
    "Rate 5%2B.md",
    ...(process.platform === "win32" ? [] : ["What?.md", "Q1:Summary.md"]),
  ];

  it.each(specialMarkdownFilenames)(
    "round-trips extracted working-copy images through message send for %s",
    async (filename) => {
      const cwd = await root();
      const gifBase64 = "R0lGODlhAQABAIAAAAAAAP///ywAAAAAAQABAAACAUwAOw==";
      const gifUri = `data:image/gif;base64,${gifBase64}`;
      const gifSha = createHash("sha256")
        .update(Buffer.from(gifBase64, "base64"))
        .digest("hex");
      const source = Buffer.from(`![Chart](${gifUri})\n`);
      const sourceSha = createHash("sha256").update(source).digest("hex");
      const signal = new AbortController().signal;

      const workingCopies = new TeamHubWorkingCopies({
        stateFiles: createHostTeamHubWorkingCopyStateFiles({
          workspacePath: cwd,
          signal,
        }),
        stateBinding: "test-context",
        integrityKey: "test-integrity-key-0000000000000000",
        files: createHostTeamHubWorkspaceFiles({
          workspacePath: cwd,
          runtimeWorkspacePath: cwd,
          readOnlyPaths: ["documents"],
          signal,
        }),
        backend: {
          download: async () => ({
            documentId: "doc-1",
            versionId: "version-1",
            name: filename,
            sha256: sourceSha,
            readOnly: false,
            content: source,
          }),
          replace: async () => {
            throw new Error("unexpected replace");
          },
        },
      });

      await workingCopies.get("doc-1", path.join(cwd, filename));

      const sidecar = `${Array.from(filename).slice(0, 20).join("")}.image-${gifSha}.gif`;
      const entries = await readdir(cwd);
      expect(entries).toContain(filename);
      expect(entries).toContain(sidecar);

      const payloads: string[] = [];
      const transport = client(async (body) => {
        payloads.push(await (body.get("file") as File).text());
        return result(body);
      });

      await executeMessageSend(
        {
          inbox_id: "room_example",
          message_segments: [{ type: "document", "content-path": filename }],
        },
        {
          client: transport,
          cwd,
          stateRoot: cwd,
          operationId: "send-special-filename",
          target: { type: "room", id: "room_example" },
        },
      );

      expect(payloads).toHaveLength(1);
      expect(payloads[0]).toContain(gifUri);
    },
  );

  it.skipIf(process.platform !== "win32")(
    "rejects colon image paths on Windows before any network call",
    async () => {
      const cwd = await root();
      await writeFile(
        path.join(cwd, "report.md"),
        "![a](photo.png%3Astream)\n",
      );
      let calls = 0;
      const transport = client(async (body) => {
        calls++;
        return result(body);
      });
      await expect(
        executeMessageSend(
          {
            inbox_id: "room_example",
            message_segments: [
              { type: "document", "content-path": "report.md" },
            ],
          },
          {
            client: transport,
            cwd,
            stateRoot: cwd,
            operationId: "windows-colon-image",
            target: { type: "room", id: "room_example" },
          },
        ),
      ).rejects.toMatchObject({ code: "invalid_input" });
      expect(calls).toBe(0);
    },
  );
});
