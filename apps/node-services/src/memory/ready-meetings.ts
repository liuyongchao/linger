import { memoryDatabase } from "./database.js";
export interface MeetingRow {
  id: string;
  room_id: string;
  started_at: Date;
  updated_at: Date;
  recording_document_id: string;
  recording_version_id: string;
  recording_filename: string;
  transcript_document_id: string;
  transcript_version_id: string;
  transcript_sha256: string;
  transcript_created_at: Date;
  title?: string | null;
}

export interface MeetingSummaryActivityRow {
  capture_id: string;
  trigger_attempts: number | null;
  eligible_recording: boolean;
  ready_for_trigger: boolean;
  ready_at: Date | null;
  private_changed_at: Date | null;
  triggers_activated_at: Date | null;
  triggers_scanned_at: Date | null;
}

/** Reads trigger and discovery state for meetings that do not yet have a summary. */
export async function queryMeetingSummaryActivity(
  agentManagementId: string,
  meetings: readonly { captureId: string; targetKey: string }[],
  sql = memoryDatabase(),
): Promise<MeetingSummaryActivityRow[]> {
  if (meetings.length === 0) return [];
  const captureIds = meetings.map((item) => item.captureId);
  const targetKeys = meetings.map((item) => item.targetKey);
  return sql<MeetingSummaryActivityRow[]>`
    WITH cursor_state AS (
      SELECT triggers_activated_at, triggers_scanned_at
      FROM memory_index.scheduler_state
      WHERE singleton
      LIMIT 1
    ),
    requested AS (
      SELECT capture_id, target_key
      FROM unnest(${captureIds}::text[], ${targetKeys}::text[])
        AS item(capture_id, target_key)
    )
    SELECT
      req.capture_id,
      trig.attempts AS trigger_attempts,
      (rec.capture_id IS NOT NULL) AS eligible_recording,
      (inp.capture_id IS NOT NULL) AS ready_for_trigger,
      rec.ready_at,
      rec.private_changed_at,
      cur.triggers_activated_at,
      cur.triggers_scanned_at
    FROM requested req
    LEFT JOIN memory_index.session_trigger_targets trig
      ON trig.target_key = req.target_key
    LEFT JOIN memory_source.subject_recordings rec
      ON rec.agent_management_id = ${agentManagementId}
      AND rec.capture_id = req.capture_id
    LEFT JOIN memory_source.meeting_summary_inputs inp
      ON inp.agent_management_id = ${agentManagementId}
      AND inp.capture_id = req.capture_id
    LEFT JOIN cursor_state cur ON true
  `;
}

// Use the same Document access boundary as Workspace. A Room membership alone
// is not sufficient, and revoked access must also hide the derived summary.
// A meeting the Human hid is gone from their own Meetings only.
export async function queryReadyMeetings(
  tenantId: string,
  ownerActorId: string,
  captureIds: string[] | null = null,
  sql = memoryDatabase(),
): Promise<MeetingRow[]> {
  return sql<MeetingRow[]>`
    SELECT id, room_id, started_at, updated_at, recording_document_id,
      recording_version_id, recording_filename, transcript_document_id,
      transcript_version_id, transcript_sha256, transcript_created_at, title
    FROM memory_source.finalized_meetings
    WHERE tenant_id = ${tenantId}
      AND (${captureIds}::text[] IS NULL OR id = ANY(${captureIds}::text[]))
      AND memory_source.human_can_read_document(${ownerActorId}, tenant_id, recording_document_id)
      AND memory_source.human_can_read_document(${ownerActorId}, tenant_id, transcript_document_id)
      AND NOT EXISTS (
        SELECT 1 FROM memory_source.hidden_meetings hidden
        WHERE hidden.tenant_id = finalized_meetings.tenant_id
          AND hidden.capture_session_id = finalized_meetings.id
      )
    ORDER BY started_at DESC, id
  `;
}
