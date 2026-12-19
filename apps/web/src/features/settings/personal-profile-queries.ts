import { queryOptions } from "@tanstack/react-query";
import type { TeamHubPersonalProfileClient } from "@/features/teamhub/teamhub-personal-profile-client";

export const personalProfileQueryKey = (tenantId: string, language?: string) =>
  language && language !== "en"
    ? (["teamhub", "personal-profile", tenantId, language] as const)
    : (["teamhub", "personal-profile", tenantId] as const);
export const personalProfileGenerationsQueryKey = (tenantId: string) =>
  ["teamhub", "personal-profile-generations", tenantId] as const;

export function personalProfileQueryOptions(
  client: TeamHubPersonalProfileClient,
  tenantId: string,
  language?: string,
) {
  return queryOptions({
    queryKey: personalProfileQueryKey(tenantId, language),
    queryFn: () => client.getPersonalProfile(tenantId, language),
    // Follows a build or display translation running in the background.
    refetchInterval: (query) =>
      query.state.data?.building_since ||
      query.state.data?.translation?.status === "pending"
        ? 3_000
        : 15_000,
    retry: false,
    staleTime: 5_000,
  });
}
