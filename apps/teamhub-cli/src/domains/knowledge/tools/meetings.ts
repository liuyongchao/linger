import { z } from "zod";

export const meetingSummaryStatusSchema = z
  .enum(["ready", "pending", "unavailable"])
  .describe(
    "Current summary generation state: ready, pending, or unavailable.",
  );

export const agentMeetingSummarySchema = z
  .object({
    capture_id: z
      .string()
      .min(1)
      .describe("Stable meeting capture session ID."),
    title: z.string().describe("Meeting title."),
    date: z.iso
      .date()
      .optional()
      .describe("Meeting local date in YYYY-MM-DD format."),
    started_at: z
      .string()
      .datetime({ offset: true })
      .describe("Meeting start time."),
    summary_ready: z
      .boolean()
      .describe("Whether a readable summary is already available."),
    summary_status: meetingSummaryStatusSchema,
    can_regenerate: z
      .boolean()
      .describe(
        "Whether summary regeneration can be requested for this meeting.",
      ),
  })
  .strict()
  .describe("One personal meeting summary record.");

export const listMeetingsSchema = {
  input: z
    .object({
      cursor: z
        .string()
        .regex(/^[0-9]{1,9}$/u)
        .optional()
        .describe("Exact next_cursor from the previous page."),
      limit: z
        .number()
        .int()
        .min(1)
        .max(100)
        .optional()
        .describe("Maximum meetings in this page; 1-100."),
    })
    .strict()
    .describe("List the Human owner's personal meetings and summary statuses."),
  output: z
    .object({
      items: z
        .array(agentMeetingSummarySchema)
        .describe("Meetings in this page."),
      next_cursor: z
        .string()
        .optional()
        .describe("Cursor for the next page when more meetings exist."),
    })
    .strict()
    .describe("A page of personal meetings."),
};

export const regenerateMeetingSummarySchema = {
  input: z
    .object({
      capture_id: z
        .string()
        .regex(/^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$/u)
        .describe("Exact capture_id from teamhub meetings list."),
    })
    .strict()
    .describe(
      "Queue regeneration of one unavailable personal meeting summary.",
    ),
  output: z
    .object({
      capture_id: z.string().min(1).describe("Meeting capture session ID."),
      summary_status: meetingSummaryStatusSchema,
    })
    .strict()
    .describe("Meeting summary regeneration status."),
};
