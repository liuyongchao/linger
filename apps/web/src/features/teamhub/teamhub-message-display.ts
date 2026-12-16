import type { TeamHubActorRef } from "./teamhub-types";

// The initial sidebar and desktop notices need only the display text. Keep
// message composition and segment validation out of their import graph.
const weChatBotSourceLine =
  /^\[WeChat group=[0-9a-f]{12} sender=[0-9a-f]{12}\]\r?\n/u;

export interface MessageDisplayInput {
  author: Pick<TeamHubActorRef, "kind">;
  raw_message: string;
}

/** WeChat Bot stores routing labels on a separate line before the message body. */
export function displayTeamHubMessageText(message: MessageDisplayInput) {
  const text = message.raw_message;
  if (message.author.kind !== "human") return text;
  const body = text.replace(weChatBotSourceLine, "");
  return body.trim() ? body : text;
}
