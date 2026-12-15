/**
 * How an Agent gathers the Human's personal context across sources. Knowledge
 * search is the first step; the personal knowledge policy describes that tool.
 * Static methodology stays in the cacheable prefix, while the per-Agent
 * granted app sources sit in the dynamic tail.
 */
export function renderConnectedAppContextSources(
  connectedApps: boolean,
  connectedAppKeys: readonly string[],
): string {
  if (!connectedApps) return "";
  const connected = new Set(connectedAppKeys);
  const apps = APP_SOURCES.flatMap(({ keys, render }) => {
    const present = keys.filter((key) => connected.has(key));
    return present.length > 0 ? [render(present)] : [];
  });
  const listed = new Set(APP_SOURCES.flatMap(({ keys }) => keys));
  const others = [...connected].filter((key) => !listed.has(key));
  if (others.length > 0) apps.push(otherApps(others));
  if (apps.length === 0) return "";
  return `<connected-app-sources>\n${apps.join("\n")}\n</connected-app-sources>`;
}

const METHOD = `<personal-context-method>
For questions about the Human's work or life, start with this conversation, memory.md if provided, and the Agent Memory index. Identify missing personal or external facts and which can change.
Search knowledge first. Check live or outside sources only for missing or changing facts. An independent source known to be necessary can run in parallel.
Before reporting a changeable fact as current, check its latest authoritative source once. Search by name or subject from the record date through today. Use verified updates and say what changed. Keep the latest record if nothing supersedes it. Flag current status as unconfirmed only when no source establishes it. Weigh both authority and recency when sources disagree.
Verify each link across sources for the same person and time. Identify any missing link. Claim only checks you made.
Once verified, lead reports with the answer and note unchecked points. Compare candidates against criteria with evidence. Show constraints and calendar or Tracking Item conflicts in plans. Show the facts behind drafts and actions. Carry constraints through follow-ups and delegated Tasks. Get approval before sending, booking, or buying.`;

const INTRO =
  "Available sources include the following and any granted apps listed in the dynamic context.";

const CALENDAR_COMMANDS: Record<string, string> = {
  google_calendar: "teamhub gcal",
  outlook: "teamhub outlook-calendar",
};
const MAIL_COMMANDS: Record<string, string> = {
  gmail: "teamhub gmail",
  outlook: "teamhub outlook",
  feishu_mail: "teamhub feishu-mail",
};
const DOCUMENT_SOURCES: Record<string, string> = {
  googledrive: "Drive (teamhub gdrive)",
  notion: "Notion (teamhub notion)",
  github: "GitHub (teamhub github)",
};

const APP_SOURCES: readonly {
  readonly keys: readonly string[];
  readonly render: (present: readonly string[]) => string;
}[] = [
  {
    keys: ["google_calendar", "outlook"],
    render: (present) =>
      `- calendar (${present.map((key) => CALENDAR_COMMANDS[key]).join(" or ")} list / free / read): scheduled meetings and events, attendees, free time.`,
  },
  {
    keys: ["gmail", "outlook", "feishu_mail"],
    render: (present) =>
      `- mail (${present.map((key) => MAIL_COMMANDS[key]).join(" or ")} list / read): the latest exchanges with people, including meeting invites, reschedules, confirmations, replies and attachments. Knowledge holds mail only up to its last import; newer mail is only here.`,
  },
  {
    keys: ["slack"],
    render: () =>
      "- Slack (teamhub slack search / read): recent team and partner discussion and progress.",
  },
  {
    keys: ["googledrive", "notion", "github"],
    render: (present) =>
      `- ${present.map((key) => DOCUMENT_SOURCES[key]).join(", ")} search / read: documents, specs, code and issues.`,
  },
];

function otherApps(keys: readonly string[]): string {
  return `- other connected apps (${keys.join(", ")}): find a tool with teamhub apps search "<the action in English, with the app name>", then run it with teamhub apps execute; each holds what its app keeps, such as events in a calendar or issues in a tracker.`;
}

const SHARED = `- Tracking Items (teamhub tracking-items list): open commitments, things waiting on others, deadlines and upcoming plans, each extracted from a message or mail named in source_ref.
- Routines (teamhub routine list): reminders and checks already scheduled in this Room.`;

const WEB =
  "- web: prices, availability, schedules and public facts, checked now.";

export const PERSONAL_CONTEXT_METHOD_STATIC = [
  METHOD,
  INTRO,
  SHARED,
  WEB,
  "</personal-context-method>",
].join("\n");
