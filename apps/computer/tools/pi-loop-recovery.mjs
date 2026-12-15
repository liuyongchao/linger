export const REPEAT_LOOP_STOP_ERROR =
  "[Linger loop guard] Stopped because the model kept requesting the same blocked tool calls without making progress.";
export const CHARACTER_SCAN_STOP_ERROR =
  "[Linger loop guard] Stopped because the model kept reading a file one character at a time.";
// A session recorded before the terminal message changed can be resumed.
const PREVIOUS_CHARACTER_SCAN_STOP_ERROR =
  "[Linger loop guard] Stopped a scan that kept reading one character per call. Read a range in one call.";

// Pi omits the failed assistant message from model input, but retains it on
// the active branch. Require both records, including on a cold session resume.
function previousLoopStop(session) {
  const edits = new Map();
  let unanswered = false;
  for (
    let entry = session?.getLeafEntry?.();
    entry;
    entry = session.getEntry(entry.parentId)
  ) {
    if (entry.type === "context_edit" && !edits.has(entry.targetId)) {
      edits.set(entry.targetId, entry.replacement);
    }
    if (entry.type === "branch_summary" || entry.type === "custom_message")
      return;
    if (entry.type !== "message") continue;
    const { message } = entry;
    if (message.role === "system") continue;
    // A connection failure can produce an empty error and retry edits
    // without the provider ever seeing the recovery boundary.
    if (message.role === "user" && unanswered) {
      unanswered = false;
      continue;
    }
    if (message.role !== "assistant" || message.stopReason !== "error") return;
    if (message.content?.length === 0) {
      unanswered = true;
      continue;
    }
    if (
      edits.get(entry.id) !== null ||
      !Array.isArray(message.content) ||
      !message.content.some((b) => b?.type === "toolCall")
    )
      return;
    if (
      message.errorMessage === CHARACTER_SCAN_STOP_ERROR ||
      message.errorMessage === PREVIOUS_CHARACTER_SCAN_STOP_ERROR
    )
      return {};
    if (message.errorMessage === REPEAT_LOOP_STOP_ERROR) {
      const last = session.getEntry(entry.parentId)?.message;
      return last?.role === "toolResult"
        ? { toolCallId: last.toolCallId, timestamp: last.timestamp }
        : {};
    }
    return;
  }
}

function isBlockedRetry(result) {
  const text = result.content?.[0]?.text;
  if (typeof text !== "string") return false;
  if (text.startsWith("[Linger loop guard] Blocked:")) return true;
  // Shell failures keep the more specific advice even when both guards match.
  if (result.toolName !== "bash" && result.toolName !== "powershell")
    return false;
  const reason =
    /^\[Linger loop guard\] Blocked after \d+ consecutive failures of (bash:|powershell:|teamhub\b)/.exec(
      text,
    );
  return reason?.[1] === result.toolName + ":" || reason?.[1] === "teamhub";
}

// Match a result from the actual stopped attempt, even when an unanswered
// input intervenes. Preserve mixed batches, assistant prose and real effects.
function omitBlockedRetries(history, stop, limit) {
  if (!stop.toolCallId) return;
  let end =
    history.findLastIndex(
      (m) =>
        m.role === "toolResult" &&
        m.toolCallId === stop.toolCallId &&
        m.timestamp === stop.timestamp,
    ) + 1;
  for (let n = 0; n < limit && end > 0; n++) {
    let first = end;
    while (history[first - 1]?.role === "toolResult") first--;
    const request = history[first - 1];
    if (
      first === end ||
      request?.role !== "assistant" ||
      !Array.isArray(request.content) ||
      request.content.length !== end - first ||
      !request.content.every((call, i) => {
        const result = history[first + i];
        return (
          call?.type === "toolCall" &&
          call.id &&
          call.id === result.toolCallId &&
          call.name === result.toolName &&
          result.isError === true &&
          isBlockedRetry(result)
        );
      })
    )
      return;
    history.splice(first - 1, end - first + 1);
    end = first - 1;
  }
}

export function registerLoopRecovery(pi, limit) {
  let stop;
  let inputTime;
  pi.on("before_agent_start", (event, ctx) => {
    stop =
      event.messageType === "user" && previousLoopStop(ctx?.sessionManager);
    inputTime = undefined;
  });
  pi.on("context", ({ messages }) => {
    if (!stop) return;
    // Anchor before this prompt across tool calls. A later steer should
    // never make us prune results from the new attempt.
    const input = messages.findLastIndex(
      (m) =>
        m.role === "user" &&
        (inputTime === undefined || m.timestamp === inputTime),
    );
    if (input < 0) return;
    inputTime = messages[input].timestamp;
    const history = messages.slice(0, input);
    omitBlockedRetries(history, stop, limit);
    const boundary = {
      role: "custom",
      customType: "linger.loop_stop",
      display: false,
      timestamp: inputTime,
      content: [
        {
          type: "text",
          text: "[Linger] The previous attempt stopped in a tool loop. Earlier plans are closed. Read only the new request to decide what to do. A greeting needs a short greeting back and nothing else. Do not mention old work or make promises unless asked. When history matters, keep facts and avoid repeating completed actions. Follow the system instructions for visible delivery.",
        },
      ],
    };
    return { messages: [...history, boundary, ...messages.slice(input)] };
  });
}
