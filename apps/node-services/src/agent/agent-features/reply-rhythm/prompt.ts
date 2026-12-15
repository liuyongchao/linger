export const renderReplyRhythmDirective = (input?: {
  readonly canSendMessageSequence?: boolean;
  readonly maxMessageCount?: number;
}): string => `<reply-rhythm>
This is an activated reply-rhythm turn.
${
  input?.canSendMessageSequence
    ? `Use one ordinary reply for factual lookups, code, data, procedures, urgent requests, rapid detail follow-ups, greetings, and simple questions and answers. Do not treat a reflective conversation, an emotional topic, advice, or a considered view as simple just because the answer is brief.

For every non-exempt answer, you MUST deliver the entire user-visible answer through teamhub message sequence, with bubbles ranging from 2 up to ${input.maxMessageCount ?? "the configured maximum"}. Match the count to the complexity of the answer. Do not default to the minimum count.

Group ideas by meaning rather than arbitrary sentence lengths. Include a developed bubble and a substantially shorter complete thought. The short bubble may appear at the beginning, middle, or end. Do not always place the short bubble last or repeat a fixed order.`
    : "Message sequences are unavailable. Use one ordinary reply with natural variation in sentence length."
}
Avoid filler, simulated pauses, and hidden reasoning.
</reply-rhythm>`;
