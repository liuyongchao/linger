import type { components } from "@linger/wire-contracts/teamhub-public/types";
import { queryOptions } from "@tanstack/react-query";

import { teamHubData } from "@/features/teamhub/teamhub-api";
import type { TeamHubClient } from "@/features/teamhub/teamhub-client";

type Schemas = components["schemas"];
export type CcdtConnectionView = Schemas["CcdtConnectionView"];
export type CcdtConnectionInput = Schemas["CcdtConnectionInput"];
export type CcdtComputerStatus = Schemas["CcdtComputerStatus"];

const ccdtPath = "/v0/tenants/{tenantId}/ccdt-connection";
const ccdtTestPath = "/v0/tenants/{tenantId}/ccdt-connection/test";
const ccdtComputerPath =
  "/v0/tenants/{tenantId}/ccdt-connection/computers/{computerId}";

export function ccdtQueryKey(tenantId: string) {
  return ["teamhub", tenantId, "ccdt-connection"] as const;
}

/** The saved CC Desk Tunnel service and each Computer's CCDT connection. */
export function ccdtQueryOptions(client: TeamHubClient, tenantId: string) {
  return queryOptions({
    queryFn: ({ signal }) =>
      teamHubData(
        client.api.GET(ccdtPath, {
          params: { path: { tenantId } },
          signal,
        }),
      ),
    queryKey: ccdtQueryKey(tenantId),
    refetchOnMount: "always",
    refetchOnWindowFocus: true,
    retry: false,
    staleTime: 10_000,
  });
}

/** Saves the service and signs every online Computer in; may take a minute. */
export function saveCcdtConnection(
  client: TeamHubClient,
  tenantId: string,
  body: CcdtConnectionInput,
) {
  return teamHubData(
    client.api.PUT(ccdtPath, { body, params: { path: { tenantId } } }),
  );
}

/** Checks every online Computer's connection again. */
export function testCcdtConnection(client: TeamHubClient, tenantId: string) {
  return teamHubData(
    client.api.POST(ccdtTestPath, { params: { path: { tenantId } } }),
  );
}

/** Forgets the service and signs every online Computer out. */
export function deleteCcdtConnection(client: TeamHubClient, tenantId: string) {
  return teamHubData(
    client.api.DELETE(ccdtPath, { params: { path: { tenantId } } }),
  );
}

/** Switches CCDT on or off for one Computer, signing it in or out. */
export function setCcdtComputer(
  client: TeamHubClient,
  tenantId: string,
  computerId: string,
  enabled: boolean,
) {
  return teamHubData(
    client.api.PUT(ccdtComputerPath, {
      body: { enabled },
      params: { path: { computerId, tenantId } },
    }),
  );
}
