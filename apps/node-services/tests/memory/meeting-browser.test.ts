import fs from "node:fs/promises";
import os from "node:os";
import path from "node:path";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import {
  browseMeetings,
  meetingDisplayPath,
  MeetingRegenerateNotFoundError,
  MeetingSummaryRegenerateUnavailableError,
  readStagedMeetingSummary,
  regenerateMeetingSummary,
} from "../../src/memory/meeting-browser.js";
import type {
  MeetingRow,
  MeetingSummaryActivityRow,
} from "../../src/memory/ready-meetings.js";
import {
  MAX_SESSION_TRIGGER_ATTEMPTS,
  sessionTriggerTargetKey,
} from "../../src/memory/session-triggers.js";
import {
  readSessionlyCheckpoint,
  sessionlyCheckpointPath,
  writeSessionlyCheckpoint,
} from "../../src/memory/sessionly-checkpoint.js";

const mocks = vi.hoisted(() => ({
  query: vi.fn(),
  subjects: vi.fn(),
  wiki: vi.fn(),
}));
vi.mock("../../src/memory/collector.js", () => ({
  loadWikiGraphSubjectsForActor: mocks.subjects,
}));
vi.mock("../../src/memory/database.js", () => ({
  memoryDatabase: () => mocks.query,
}));
vi.mock("../../src/memory/wiki-index.js", () => ({
  readIndexedWiki: mocks.wiki,
}));
let root: string;
/** The indexed published Wiki: page path to Markdown. */
let published: Map<string, string>;
/** Summary activity rows returned by queryMeetingSummaryActivity. */
let activityRows: MeetingSummaryActivityRow[];
/** Candidate rows returned by queryRecordingCandidates. */
let candidateRows: Record<string, unknown>[];
const summaryPath = `sessions/2026-09-24/capture_12345678.md`;
const row: MeetingRow = {
  id: "capture_12345678",
  room_id: "room_a",
  started_at: new Date("2026-09-23T15:59:58Z"),
  updated_at: new Date("2026-09-24T00:02:00Z"),
  transcript_created_at: new Date("2026-09-23T16:02:00Z"),
  recording_document_id: "audio",
  recording_version_id: "audio_v1",
  recording_filename: "capture.m4a",
  transcript_document_id: "text",
  transcript_version_id: "text_v1",
  transcript_sha256: "hash",
};
function mockSql(meetings: MeetingRow[]) {
  mocks.query.mockImplementation((strings: TemplateStringsArray) => {
    const sql = strings.join("?");
    if (sql.includes("FROM memory_source.finalized_meetings"))
      return Promise.resolve(meetings);
    if (sql.includes("FROM requested req"))
      return Promise.resolve(activityRows);
    if (sql.includes("FROM memory_source.meeting_summary_inputs"))
      return Promise.resolve(candidateRows);
    return Promise.resolve([]);
  });
}
beforeEach(async () => {
  root = await fs.mkdtemp(path.join(os.tmpdir(), "meeting-browser-"));
  published = new Map();
  activityRows = [];
  candidateRows = [];
  mockSql([row]);
  mocks.wiki.mockImplementation(
    async (_tenant: string, _owner: string, keys?: string[]) => ({
      revision: "wiki_v1",
      pages: [...published]
        .filter(([key]) => !keys || keys.includes(key))
        .map(([key, content]) => ({ key, title: key, content, metadata: {} })),
    }),
  );
  mocks.subjects.mockResolvedValue([
    { tenantId: "tenant_a", agentManagementId: "agent_a" },
  ]);
});
afterEach(async () => {
  vi.clearAllMocks();
  vi.unstubAllEnvs();
  await fs.rm(root, { recursive: true, force: true });
});

async function publishSummary(
  sourceVersion = "text_v1:hash",
  subject = "agent_a",
) {
  published.set(
    summaryPath,
    `---
type: Session
sources:
  - id: R1
    resource: teamhub://documents/text/versions/${sourceVersion.split(":")[0]}
---

# Meeting summary

Decisions.
`,
  );
  const state = path.join(root, subject, "memory-state");
  await fs.mkdir(state, { recursive: true });
  await fs.writeFile(
    path.join(state, "wiki-file-paths.json"),
    JSON.stringify({
      [summaryPath]: "timeline/meetings/2026-09-23 23-59-58.md",
    }),
  );
  await writeSessionlyCheckpoint(root, {
    date: "2026-09-24",
    memorySubjectKey: subject,
    roomId: row.room_id,
    recordingId: row.id,
    sourceVersion,
    lastMessage: {
      messageId: "text_v1",
      createdAt: row.updated_at.toISOString(),
    },
  });
}

async function summaryReady(meeting = row, subjectKey = "agent_a") {
  mocks.query.mockResolvedValueOnce([meeting]);
  mocks.subjects.mockResolvedValueOnce([
    { tenantId: "tenant_a", agentManagementId: subjectKey },
  ]);
  const page = await browseMeetings({
    dataRoot: root,
    tenantId: "tenant_a",
    ownerActorId: "human_a",
  });
  return page.items[0]?.meeting?.summary_ready;
}

describe("Meetings virtual browser", () => {
  it("uses the local start time to the second, not completion or transcript date", () => {
    expect(meetingDisplayPath(row.started_at)).toBe(
      "Meetings/2026/09/23/Meeting 23-59-58",
    );
    expect(meetingDisplayPath(new Date("2026-09-23T16:00:00Z"))).toBe(
      "Meetings/2026/09/24/Meeting 00-00-00",
    );
    vi.stubEnv("TZ", "America/New_York");
    expect(meetingDisplayPath(new Date("2026-09-23T16:00:00Z"))).toBe(
      "Meetings/2026/09/23/Meeting 12-00-00",
    );
  });
  it("shows historical ready files without requiring a summary or AnotherMe", async () => {
    mocks.subjects.mockResolvedValue([]);
    const page = await browseMeetings({
      dataRoot: root,
      tenantId: "tenant_a",
      ownerActorId: "human_a",
    });
    expect(page.items[0]?.meeting).toMatchObject({
      summary_ready: false,
      summary_status: "unavailable",
      recording_filename: "recording.m4a",
      transcript_version_id: "text_v1",
    });
    expect(await fs.readdir(root)).toEqual([]);
    const sql = mocks.query.mock.calls[0]![0].join("?");
    expect(sql).toContain("FROM memory_source.finalized_meetings");
    expect(sql).toContain(
      "memory_source.human_can_read_document(?, tenant_id, recording_document_id)",
    );
    expect(sql).toContain(
      "memory_source.human_can_read_document(?, tenant_id, transcript_document_id)",
    );
  });
  it("maps committed summary across midnight without copying or changing the Session", async () => {
    await publishSummary();
    const input = {
      dataRoot: root,
      tenantId: "tenant_a",
      ownerActorId: "human_a",
    };
    const page = await browseMeetings(input);
    expect(page.items[0]?.meeting).toMatchObject({
      summary_ready: true,
      summary_path: "timeline/meetings/2026-09-23 23-59-58.md",
    });
    expect(page.items[0]?.content).toBe("");
    const detail = await browseMeetings({
      ...input,
      entryId: page.items[0]!.id,
    });
    expect(detail.items[0]?.content).toContain("Decisions.");
    expect(mocks.wiki).toHaveBeenCalledWith("tenant_a", "human_a", [
      summaryPath,
    ]);
  });
  it("opens the saved Session before Wiki publication and verifies frozen evidence on reuse", async () => {
    const markdown =
      "---\ntype: Session\nsources:\n  - resource: teamhub://documents/text/versions/text_v1\n---\n\nDecisions.";
    const source = {
      generator: { tenantId: "tenant_a", agentActorId: "another_me_a" },
      representedHumanActorId: "human_a",
      sessionId: row.id,
      date: "2026-09-24",
      roomId: row.room_id,
      transcriptDocumentId: "text",
      transcriptDocumentVersionId: "text_v1",
    };
    await writeSessionlyCheckpoint(root, {
      date: source.date,
      memorySubjectKey: "agent_a",
      roomId: row.room_id,
      recordingId: row.id,
      sourceVersion: "text_v1:hash",
      summary: { markdown, rawSha256: "hash" },
      lastMessage: {
        messageId: "text_v1",
        createdAt: row.updated_at.toISOString(),
      },
    });
    const input = {
      dataRoot: root,
      tenantId: "tenant_a",
      ownerActorId: "human_a",
    };
    const page = await browseMeetings(input);
    expect(page.items[0]?.meeting?.summary_ready).toBe(true);
    const detail = await browseMeetings({
      ...input,
      entryId: page.items[0]!.id,
    });
    expect(detail.items[0]?.content).toBe(markdown);
    expect(mocks.wiki).not.toHaveBeenCalled();
    expect(await readStagedMeetingSummary(root, source, "hash")).toBe(markdown);
    expect(
      await readStagedMeetingSummary(root, source, "different"),
    ).toBeUndefined();
    expect(
      await readStagedMeetingSummary(
        root,
        { ...source, transcriptDocumentId: "other" },
        "hash",
      ),
    ).toBeUndefined();
    expect(await summaryReady({ ...row, transcript_version_id: "new" })).toBe(
      false,
    );
    expect(await summaryReady(row, "agent_b")).toBe(false);
    expect(mocks.wiki).not.toHaveBeenCalled();
  });

  it("fetches only published fallbacks and keeps the filename of a saved summary", async () => {
    await publishSummary();
    const markdown = published.get(summaryPath)!;
    const legacy = { ...row, id: "capture_legacy" };
    const legacyPath = "sessions/2026-09-24/capture_legacy.md";
    published.set(legacyPath, markdown);
    const checkpoint = {
      date: "2026-09-24",
      memorySubjectKey: "agent_a",
      roomId: row.room_id,
      sourceVersion: "text_v1:hash",
      lastMessage: {
        messageId: "text_v1",
        createdAt: row.updated_at.toISOString(),
      },
    };
    await writeSessionlyCheckpoint(root, {
      ...checkpoint,
      recordingId: row.id,
      summary: { markdown, rawSha256: "hash" },
    });
    await writeSessionlyCheckpoint(root, {
      ...checkpoint,
      recordingId: legacy.id,
    });
    mocks.query.mockResolvedValue([
      row,
      legacy,
      { ...row, id: "capture_pending" },
    ]);
    const input = {
      dataRoot: root,
      tenantId: "tenant_a",
      ownerActorId: "human_a",
    };
    const page = await browseMeetings(input);
    expect(mocks.wiki).toHaveBeenCalledExactlyOnceWith("tenant_a", "human_a", [
      legacyPath,
    ]);
    expect(page.items.map((item) => item.meeting?.summary_ready)).toEqual([
      true,
      true,
      false,
    ]);
    const detail = await browseMeetings({
      ...input,
      entryId: page.items[0]!.id,
    });
    expect(detail.items[0]?.meeting?.summary_path).toBe(
      "timeline/meetings/2026-09-23 23-59-58.md",
    );
    expect(mocks.wiki).toHaveBeenCalledOnce();
  });

  it("does not expose stale summaries or summaries from another subject", async () => {
    await publishSummary("text_old:old");
    expect(await summaryReady()).toBe(false);
    await publishSummary("text_v1:hash", "agent_other");
    expect(await summaryReady()).toBe(false);
    await publishSummary("text_v1:hashother");
    expect(await summaryReady()).toBe(false);
  });
  it("keeps the summary when the recorder's private notes extend the source version", async () => {
    await publishSummary("text_v1:hash:0123456789abcdef");
    expect(await summaryReady()).toBe(true);
  });
  it("never presents collected Raw as a generated meeting summary", async () => {
    await publishSummary();
    const raw = path.join(
      root,
      "agent_a/memory-state/evidence/2026-09-24/sessions/recordings",
      row.id + ".md",
    );
    await fs.mkdir(path.dirname(raw), { recursive: true });
    await fs.writeFile(
      raw,
      "# Recording\n\n## Authoritative Raw Evidence\n\nFull transcript.",
    );
    published.clear();
    const page = await browseMeetings({
      dataRoot: root,
      tenantId: "tenant_a",
      ownerActorId: "human_a",
    });
    expect(page.items[0]?.meeting?.summary_ready).toBe(false);
    expect(page.items[0]?.meeting?.summary_path).toBeUndefined();
    expect(await fs.readFile(raw, "utf8")).toContain("Full transcript.");
  });

  it.each([
    "---\ntype: Session\nsources:\n  - resource: teamhub://documents/text/versions/old\n---\n\nOld summary.",
    "---\ntype: Session\nsources:\n  - resource: teamhub://documents/unrelated/versions/text_v1\n---\n\nOther recording.",
    "---\ntype: Session\n---\n\nUncited summary.",
    "---\ntype: Session Evidence\nsources:\n  - resource: teamhub://documents/text/versions/text_v1\n---\n\nRaw evidence.",
  ])("rejects a Session without current raw provenance", async (content) => {
    await publishSummary();
    published.set(summaryPath, content);
    expect(await summaryReady()).toBe(false);
  });

  it("requires the published page as well as the committed checkpoint", async () => {
    await publishSummary();
    published.delete(summaryPath);
    expect(await summaryReady()).toBe(false);
  });
  it("keeps duplicate-second meetings separate and rejects unknown or unauthorized IDs", async () => {
    mocks.query.mockResolvedValue([row, { ...row, id: "capture_87654321" }]);
    const input = {
      dataRoot: root,
      tenantId: "tenant_a",
      ownerActorId: "human_a",
    };
    const first = await browseMeetings({ ...input, limit: 1 });
    const second = await browseMeetings({
      ...input,
      limit: 1,
      cursor: first.next_cursor,
    });
    expect(first.items[0]?.path).not.toBe(second.items[0]?.path);
    expect(first.items[0]?.id).not.toBe(second.items[0]?.id);
    mocks.query.mockResolvedValue([]);
    expect(
      (await browseMeetings({ ...input, entryId: first.items[0]!.id })).items,
    ).toEqual([]);
  });

  it("exposes a ready generated title on the entry and meeting while keeping the timestamp path", async () => {
    mocks.query.mockResolvedValue([
      { ...row, title: "  Q4 launch sync  " },
      { ...row, id: "capture_blank", title: "   " },
    ]);
    const page = await browseMeetings({
      dataRoot: root,
      tenantId: "tenant_a",
      ownerActorId: "human_a",
    });
    expect(page.items[0]).toMatchObject({
      path: "Meetings/2026/09/23/Meeting 23-59-58 (12345678)",
      title: "Q4 launch sync",
      meeting: {
        capture_id: "capture_12345678",
        title: "Q4 launch sync",
      },
    });
    expect(page.items[1]?.title).toBe("Meeting 23-59-58 (re_blank)");
    expect(page.items[1]?.meeting?.title).toBeUndefined();
  });

  it("prefers the personal summary over shared quick notes, ignoring recording-ID titles", async () => {
    await publishSummary();
    published.set(
      summaryPath,
      `---
type: Session
title: "Q4 Pricing Review"
sources:
  - id: R1
    resource: teamhub://documents/text/versions/text_v1
---

# Q4 Pricing Review

Decisions.
`,
    );
    const input = {
      dataRoot: root,
      tenantId: "tenant_a",
      ownerActorId: "human_a",
    };
    const fallback = await browseMeetings(input);
    expect(fallback.items[0]).toMatchObject({
      title: "Q4 Pricing Review",
      meeting: {
        capture_id: "capture_12345678",
        title: "Q4 Pricing Review",
      },
    });

    // Shared quick notes may be in a different language.
    mocks.query.mockResolvedValue([{ ...row, title: "Quick Notes Title" }]);
    const untagged = await browseMeetings(input);
    expect(untagged.items[0]?.meeting?.title).toBe("Quick Notes Title");
    published.set(
      summaryPath,
      published
        .get(summaryPath)!
        .replace("type: Session", "type: Session\nlanguage: en"),
    );
    const preferred = await browseMeetings(input);
    expect(preferred.items[0]?.meeting?.title).toBe("Q4 Pricing Review");

    // Legacy summary titles containing the capture ID are ignored.
    mocks.query.mockResolvedValue([row]);
    published.set(
      summaryPath,
      `---
type: Session
title: "Recording capture_12345678"
sources:
  - id: R1
    resource: teamhub://documents/text/versions/text_v1
---

# Recording capture_12345678
`,
    );
    const legacy = await browseMeetings(input);
    expect(legacy.items[0]?.title).toBe("Meeting 23-59-58");
    expect(legacy.items[0]?.meeting?.title).toBeUndefined();
  });

  it("distinguishes ready, pending, and unavailable summary states from trigger and discovery state", async () => {
    vi.useFakeTimers();
    const now = new Date("2026-09-26T00:00:00Z");
    vi.setSystemTime(now);
    try {
      const input = {
        dataRoot: root,
        tenantId: "tenant_a",
        ownerActorId: "human_a",
      };
      const baseActivity = (
        overrides: Partial<MeetingSummaryActivityRow> = {},
      ): MeetingSummaryActivityRow => ({
        capture_id: row.id,
        trigger_attempts: null,
        eligible_recording: true,
        ready_for_trigger: true,
        ready_at: new Date("2026-09-25T23:00:00Z"),
        private_changed_at: null,
        triggers_activated_at: new Date("2026-09-20T00:00:00Z"),
        triggers_scanned_at: new Date("2026-09-25T23:59:00Z"),
        ...overrides,
      });

      // Ready summary skips the activity query entirely and cannot regenerate.
      await publishSummary();
      mocks.query.mockClear();
      let page = await browseMeetings(input);
      expect(page.items[0]?.meeting?.summary_status).toBe("ready");
      expect(page.items[0]?.meeting?.can_regenerate).toBe(false);
      expect(mocks.query).toHaveBeenCalledTimes(1);

      // Summary-less checkpoint without an active trigger is unavailable and regenerable.
      published.clear();
      activityRows = [baseActivity()];
      page = await browseMeetings(input);
      expect(page.items[0]?.meeting?.summary_ready).toBe(false);
      expect(page.items[0]?.meeting?.summary_status).toBe("unavailable");
      expect(page.items[0]?.meeting?.can_regenerate).toBe(true);

      // The activity query passes the exact trigger target key for the unresolved meeting.
      const activityCall = mocks.query.mock.calls.find(([strings]) =>
        (strings as TemplateStringsArray)
          .join("?")
          .includes("FROM requested req"),
      );
      expect(activityCall).toBeDefined();
      expect(activityCall![2]).toEqual([
        sessionTriggerTargetKey({
          tenantId: "tenant_a",
          memorySubjectKey: "agent_a",
          date: "2026-09-24",
          roomId: row.room_id,
          recordingId: row.id,
        }),
      ]);

      // Active trigger with attempts remaining stays pending even when a checkpoint exists.
      activityRows = [baseActivity({ trigger_attempts: 2 })];
      page = await browseMeetings(input);
      expect(page.items[0]?.meeting?.summary_status).toBe("pending");

      // Trigger that exhausted retries is unavailable immediately.
      activityRows = [
        baseActivity({ trigger_attempts: MAX_SESSION_TRIGGER_ATTEMPTS }),
      ];
      page = await browseMeetings(input);
      expect(page.items[0]?.meeting?.summary_status).toBe("unavailable");
      expect(page.items[0]?.meeting?.can_regenerate).toBe(true);

      // Summary-less checkpoint held back by Quick Notes is unavailable and not yet regenerable.
      activityRows = [
        baseActivity({
          trigger_attempts: MAX_SESSION_TRIGGER_ATTEMPTS,
          ready_for_trigger: false,
        }),
      ];
      page = await browseMeetings(input);
      expect(page.items[0]?.meeting?.summary_status).toBe("unavailable");
      expect(page.items[0]?.meeting?.can_regenerate).toBe(false);

      // Without a checkpoint: pending while quick notes hold discovery back.
      const freshRow: MeetingRow = { ...row, id: "capture_fresh" };
      mockSql([freshRow]);
      activityRows = [
        baseActivity({
          capture_id: freshRow.id,
          ready_for_trigger: false,
          triggers_activated_at: null,
          triggers_scanned_at: null,
        }),
      ];
      page = await browseMeetings(input);
      expect(page.items[0]?.meeting?.summary_status).toBe("pending");
      expect(page.items[0]?.meeting?.can_regenerate).toBe(false);

      // Eligible recording within the 48-hour discovery window stays pending until scanned or exhausted.
      activityRows = [
        baseActivity({
          capture_id: freshRow.id,
          ready_at: new Date("2026-09-25T12:00:00Z"),
        }),
      ];
      page = await browseMeetings(input);
      expect(page.items[0]?.meeting?.summary_status).toBe("pending");
      expect(page.items[0]?.meeting?.can_regenerate).toBe(false);

      // Older recording outside the 48-hour discovery window with no trigger row is unavailable and regenerable.
      activityRows = [
        baseActivity({
          capture_id: freshRow.id,
          ready_at: new Date("2026-09-23T00:00:00Z"),
        }),
      ];
      page = await browseMeetings(input);
      expect(page.items[0]?.meeting?.summary_status).toBe("unavailable");
      expect(page.items[0]?.meeting?.can_regenerate).toBe(true);

      // Recording that predates monitor activation is unavailable and regenerable.
      activityRows = [
        baseActivity({
          capture_id: freshRow.id,
          ready_at: new Date("2026-09-25T12:00:00Z"),
          triggers_activated_at: new Date("2026-09-25T18:00:00Z"),
        }),
      ];
      page = await browseMeetings(input);
      expect(page.items[0]?.meeting?.summary_status).toBe("unavailable");
      expect(page.items[0]?.meeting?.can_regenerate).toBe(true);

      // Recording not eligible in subject_recordings is unavailable and not regenerable.
      activityRows = [
        baseActivity({
          capture_id: freshRow.id,
          eligible_recording: false,
          ready_for_trigger: false,
          ready_at: null,
        }),
      ];
      page = await browseMeetings(input);
      expect(page.items[0]?.meeting?.summary_status).toBe("unavailable");
      expect(page.items[0]?.meeting?.can_regenerate).toBe(false);
    } finally {
      vi.useRealTimers();
    }
  });

  it("regenerates an unavailable meeting summary by removing summary-less checkpoint and waking triggers", async () => {
    const now = new Date("2026-09-26T00:00:00Z");
    await writeSessionlyCheckpoint(root, {
      date: "2026-09-24",
      memorySubjectKey: "agent_a",
      roomId: row.room_id,
      recordingId: row.id,
      sourceVersion: "text_v1:hash",
      lastMessage: {
        messageId: "text_v1",
        createdAt: row.updated_at.toISOString(),
      },
    });
    activityRows = [
      {
        capture_id: row.id,
        trigger_attempts: MAX_SESSION_TRIGGER_ATTEMPTS,
        eligible_recording: true,
        ready_for_trigger: true,
        ready_at: new Date("2026-09-23T16:02:00Z"),
        private_changed_at: null,
        triggers_activated_at: new Date("2026-09-20T00:00:00Z"),
        triggers_scanned_at: new Date("2026-09-25T23:59:00Z"),
      },
    ];
    candidateRows = [
      {
        id: row.id,
        tenant_id: "tenant_a",
        room_id: row.room_id,
        room_name: "Founder sync",
        document_id: row.transcript_document_id,
        version_id: row.transcript_version_id,
        sha256: row.transcript_sha256,
        size_bytes: 1024,
        started_at: row.started_at,
        ready_at: new Date("2026-09-23T16:02:00Z"),
        source_date_at: row.transcript_created_at,
        duration_ms: 120_000,
        creator_id: "human_a",
        creator_name: "Alice",
        agent_is_member: true,
        human_is_member: true,
        recording_start_offset_ms: 0,
        private_questions: null,
        title: null,
        output_language: null,
      },
    ];
    const enqueueRecording = vi.fn(
      async (_target, _now, prepare?: () => Promise<"enqueue" | "ready">) =>
        (await prepare?.()) === "ready"
          ? ("ready" as const)
          : ("enqueued" as const),
    );
    const wakeTriggers = vi.fn();
    const result = await regenerateMeetingSummary({
      dataRoot: root,
      tenantId: "tenant_a",
      ownerActorId: "human_a",
      captureId: row.id,
      enqueueRecording,
      wakeTriggers,
      now,
    });
    expect(result).toEqual({
      capture_id: row.id,
      summary_status: "pending",
    });
    expect(
      await readSessionlyCheckpoint(root, {
        date: "2026-09-24",
        memorySubjectKey: "agent_a",
        roomId: row.room_id,
        recordingId: row.id,
      }),
    ).toBeUndefined();
    expect(enqueueRecording).toHaveBeenCalledWith(
      {
        tenantId: "tenant_a",
        memorySubjectKey: "agent_a",
        roomId: row.room_id,
        date: "2026-09-24",
        recordingId: row.id,
        version: "text_v1:hash",
        messageId: "text_v1",
        messageCreatedAt: "2026-09-23T16:02:00.000Z",
        lastActivityAt: now.toISOString(),
      },
      now,
      expect.any(Function),
    );
    expect(wakeTriggers).toHaveBeenCalledTimes(1);
  });

  it("preserves a newly written summary checkpoint if a concurrent run finishes before prepare", async () => {
    activityRows = [
      {
        capture_id: row.id,
        trigger_attempts: MAX_SESSION_TRIGGER_ATTEMPTS,
        eligible_recording: true,
        ready_for_trigger: true,
        ready_at: new Date("2026-09-23T16:02:00Z"),
        private_changed_at: null,
        triggers_activated_at: new Date("2026-09-20T00:00:00Z"),
        triggers_scanned_at: new Date("2026-09-25T23:59:00Z"),
      },
    ];
    candidateRows = [
      {
        id: row.id,
        tenant_id: "tenant_a",
        room_id: row.room_id,
        room_name: "Founder sync",
        document_id: row.transcript_document_id,
        version_id: row.transcript_version_id,
        sha256: row.transcript_sha256,
        size_bytes: 1024,
        started_at: row.started_at,
        ready_at: new Date("2026-09-23T16:02:00Z"),
        source_date_at: row.transcript_created_at,
        duration_ms: 120_000,
        creator_id: "human_a",
        creator_name: "Alice",
        agent_is_member: true,
        human_is_member: true,
        recording_start_offset_ms: 0,
        private_questions: null,
        title: null,
        output_language: null,
      },
    ];
    const markdown =
      "---\ntype: Session\nsources:\n  - resource: teamhub://documents/text/versions/text_v1\n---\n\nFresh summary.";
    const wakeTriggers = vi.fn();
    const result = await regenerateMeetingSummary({
      dataRoot: root,
      tenantId: "tenant_a",
      ownerActorId: "human_a",
      captureId: row.id,
      wakeTriggers,
      enqueueRecording: async (_target, _now, prepare) => {
        // Simulate another run finishing and writing the valid summary checkpoint right before prepare().
        await writeSessionlyCheckpoint(root, {
          date: "2026-09-24",
          memorySubjectKey: "agent_a",
          roomId: row.room_id,
          recordingId: row.id,
          sourceVersion: "text_v1:hash",
          summary: { markdown, rawSha256: "hash" },
          lastMessage: {
            messageId: "text_v1",
            createdAt: row.updated_at.toISOString(),
          },
        });
        return (await prepare?.()) === "ready" ? "ready" : "enqueued";
      },
    });
    expect(result).toEqual({
      capture_id: row.id,
      summary_status: "ready",
    });
    expect(wakeTriggers).not.toHaveBeenCalled();
    expect(
      await readSessionlyCheckpoint(root, {
        date: "2026-09-24",
        memorySubjectKey: "agent_a",
        roomId: row.room_id,
        recordingId: row.id,
      }),
    ).toMatchObject({ summary: { markdown } });
  });

  it("handles idempotent ready/pending states and error cases in regenerateMeetingSummary", async () => {
    const enqueueRecording = vi.fn(async () => "enqueued" as const);
    const wakeTriggers = vi.fn();
    const call = (captureId = row.id) =>
      regenerateMeetingSummary({
        dataRoot: root,
        tenantId: "tenant_a",
        ownerActorId: "human_a",
        captureId,
        enqueueRecording,
        wakeTriggers,
      });

    // Invalid capture ID & checkpoint date validation
    await expect(call("../bad")).rejects.toThrow(TypeError);
    expect(() =>
      sessionlyCheckpointPath(root, {
        date: "../2026-09-24",
        memorySubjectKey: "agent_a",
        roomId: row.room_id,
        recordingId: row.id,
      }),
    ).toThrow();

    // Already ready -> idempotent ready without touching triggers
    await publishSummary();
    expect(await call()).toEqual({
      capture_id: row.id,
      summary_status: "ready",
    });
    expect(enqueueRecording).not.toHaveBeenCalled();

    // Active pending trigger -> idempotent pending
    published.clear();
    activityRows = [
      {
        capture_id: row.id,
        trigger_attempts: 1,
        eligible_recording: true,
        ready_for_trigger: true,
        ready_at: new Date("2026-09-25T23:00:00Z"),
        private_changed_at: null,
        triggers_activated_at: new Date("2026-09-20T00:00:00Z"),
        triggers_scanned_at: new Date("2026-09-25T23:59:00Z"),
      },
    ];
    expect(await call()).toEqual({
      capture_id: row.id,
      summary_status: "pending",
    });
    expect(enqueueRecording).not.toHaveBeenCalled();

    // Held back by Quick Notes while summary-less checkpoint exists -> conflict (cannot reset yet)
    activityRows = [
      {
        capture_id: row.id,
        trigger_attempts: null,
        eligible_recording: true,
        ready_for_trigger: false,
        ready_at: new Date("2026-09-25T23:00:00Z"),
        private_changed_at: null,
        triggers_activated_at: new Date("2026-09-20T00:00:00Z"),
        triggers_scanned_at: new Date("2026-09-25T23:59:00Z"),
      },
    ];
    await expect(call()).rejects.toThrow(
      MeetingSummaryRegenerateUnavailableError,
    );

    // Fresh recording (no checkpoint, no trigger) held back by Quick Notes -> idempotent pending
    const freshRow: MeetingRow = { ...row, id: "capture_fresh_qn" };
    mockSql([freshRow]);
    activityRows = [
      {
        capture_id: freshRow.id,
        trigger_attempts: null,
        eligible_recording: true,
        ready_for_trigger: false,
        ready_at: new Date("2026-09-25T23:00:00Z"),
        private_changed_at: null,
        triggers_activated_at: null,
        triggers_scanned_at: null,
      },
    ];
    expect(await call(freshRow.id)).toEqual({
      capture_id: freshRow.id,
      summary_status: "pending",
    });
    mockSql([row]);

    // Ineligible recording -> unavailable conflict error
    activityRows = [
      {
        capture_id: row.id,
        trigger_attempts: null,
        eligible_recording: false,
        ready_for_trigger: false,
        ready_at: null,
        private_changed_at: null,
        triggers_activated_at: null,
        triggers_scanned_at: null,
      },
    ];
    await expect(call()).rejects.toThrow(
      MeetingSummaryRegenerateUnavailableError,
    );

    // Missing AnotherMe -> unavailable conflict error
    mocks.subjects.mockResolvedValueOnce([]);
    await expect(call()).rejects.toThrow(
      MeetingSummaryRegenerateUnavailableError,
    );

    // Hidden or unreadable meeting -> not found error
    mockSql([]);
    await expect(call()).rejects.toThrow(MeetingRegenerateNotFoundError);
    expect(wakeTriggers).not.toHaveBeenCalled();
  });
});
