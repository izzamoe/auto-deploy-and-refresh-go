"use client";

// Addendum 003-C (FR-C02): the release notes, loaded in pages by the server cursor. The notes
// belong to the running build, so they are fetched when the page opens (and on retry), never
// polled and never pushed.
import { useInfiniteQuery } from "@tanstack/react-query";
import { apiFetch } from "@/lib/api/client";
import type { Ok } from "@/lib/api/client";

export const CHANGELOG_PAGE_SIZE = 20;

export function useChangelog() {
  return useInfiniteQuery({
    queryKey: ["changelog"] as const,
    queryFn: ({ pageParam, signal }) => apiFetch<Ok<"getChangelog">>("/changelog", { query: { limit: CHANGELOG_PAGE_SIZE, cursor: pageParam }, signal }),
    initialPageParam: undefined as string | undefined,
    getNextPageParam: (last) => last.nextCursor ?? undefined,
    refetchOnWindowFocus: false,
    staleTime: Infinity,
  });
}
