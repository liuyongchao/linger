import { serviceCredential } from "@linger/service-kit/node";

import { resolveConfiguredPath } from "../paths.js";
import { teamHubBaseUrl } from "../teamhub-base-url.js";

export interface ChannelsConfig {
  readonly teamHubBaseUrl: string;
  /** Calls TeamHub internal channel routes; undefined without LINGER_SECRET_SEED. */
  readonly teamHubCredential: string | undefined;
  /** Authenticates TeamHub's reconcile, wake, and pairing calls into Node Services. */
  readonly managementCredential: string | undefined;
  readonly wechatBot?: { configFile: string; databaseUrl: string };
}

export function readChannelsConfig(
  environment: NodeJS.ProcessEnv,
): ChannelsConfig {
  const file = environment.LINGER_WECHAT_BOT_CONFIG_FILE?.trim();
  return Object.freeze({
    ...(file
      ? {
          wechatBot: {
            configFile: resolveConfiguredPath(file),
            databaseUrl: environment.TEAMHUB_DATABASE_URL?.trim() ?? "",
          },
        }
      : {}),
    teamHubBaseUrl: teamHubBaseUrl(environment),
    teamHubCredential: serviceCredential("teamhub-internal", environment),
    managementCredential: serviceCredential(
      "node-services-internal",
      environment,
    ),
  });
}
