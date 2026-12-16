import type { components } from "@linger/wire-contracts/teamhub-public/types";

import { teamHubData, type TeamHubApi } from "@/features/teamhub/teamhub-api";

export type BotRequest = components["schemas"]["WeChatBotOwnerRequest"];
export type BotState = components["schemas"]["WeChatBotOwnerResponse"];
export type BotAuthorization = components["schemas"]["WeChatBotAuthorization"];
export type DirectoryItem = components["schemas"]["WeChatBotDirectoryItem"];
export type WakePolicy = components["schemas"]["WeChatBotWakePolicy"];
export type GroupRule = components["schemas"]["WeChatBotGroupPolicy"];

export function requestBot(
  api: TeamHubApi,
  body: BotRequest,
  signal?: AbortSignal,
): Promise<BotState> {
  const timeout = AbortSignal.timeout(
    body.action === "avatars" ? 45_000 : 15_000,
  );
  return teamHubData(
    api.POST("/v0/wechat-bot", {
      body,
      redirect: "error",
      signal: signal ? AbortSignal.any([signal, timeout]) : timeout,
    }),
  );
}
