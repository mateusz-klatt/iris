import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { listAgents, type Agent } from "./api";

const pageSize = 100;

function isAbort(error: unknown): boolean {
  return error instanceof Error && error.name === "AbortError";
}

function mergeAgents(base: Agent[], incoming: Agent[]): Agent[] {
  if (incoming.length === 0) return base;
  const seen = new Set(base.map((item) => item.id));
  const added = incoming.filter((item) => !seen.has(item.id));
  return added.length === 0 ? base : [...base, ...added];
}

export interface InactiveAgentsState {
  agents: Agent[];
  hasMore: boolean;
  loading: boolean;
  error: boolean;
  loadMore: () => void;
  retry: () => void;
  reload: () => void;
}

/**
 * Loads omitted inactive agents on demand from `GET /v1/ui/agents?state=inactive` (#778).
 * When more pages remain on the hub, also queries by `name_prefix` for the active search term
 * so large fleets stay searchable without fetching every page upfront.
 */
export function useInactiveAgents(enabled: boolean, hasHidden: boolean, searchQuery: string): InactiveAgentsState {
  const [pages, setPages] = useState<Agent[]>([]);
  const [next, setNext] = useState<string | undefined>(undefined);
  const [loaded, setLoaded] = useState(false);
  const [loading, setLoading] = useState(false);
  const [errorCursor, setErrorCursor] = useState<string | null | undefined>(undefined);
  const [searchMatches, setSearchMatches] = useState<Agent[]>([]);
  const [searching, setSearching] = useState(false);
  const pageControllerRef = useRef<AbortController | null>(null);

  const fetchPage = useCallback((cursor: string | undefined) => {
    pageControllerRef.current?.abort();
    const controller = new AbortController();
    pageControllerRef.current = controller;
    setLoading(true);
    setErrorCursor(undefined);
    void listAgents({ state: "inactive", limit: pageSize, ...(cursor === undefined ? {} : { before: cursor }) }, controller.signal).then(
      (page) => {
        if (controller.signal.aborted) return;
        setPages((current) => (cursor === undefined ? page.agents : mergeAgents(current, page.agents)));
        setNext(page.next);
        setLoaded(true);
        setLoading(false);
      },
      (error: unknown) => {
        if (controller.signal.aborted) return;
        if (!isAbort(error)) {
          setErrorCursor(cursor ?? null);
        }
        setLoading(false);
      },
    );
  }, []);

  useEffect(() => () => {
    pageControllerRef.current?.abort();
  }, []);

  useEffect(() => {
    if (!hasHidden) {
      pageControllerRef.current?.abort();
      setPages([]);
      setNext(undefined);
      setLoaded(false);
      setLoading(false);
      setErrorCursor(undefined);
      setSearchMatches([]);
      setSearching(false);
    }
  }, [hasHidden]);

  useEffect(() => {
    if (!enabled || !hasHidden || loaded) return;
    fetchPage(undefined);
    return () => {
      pageControllerRef.current?.abort();
    };
  }, [enabled, fetchPage, hasHidden, loaded]);

  const trimmedSearch = searchQuery.trim();
  const canSearchServer = enabled && hasHidden && next !== undefined && trimmedSearch !== "";

  useEffect(() => {
    if (!canSearchServer) {
      setSearchMatches([]);
      setSearching(false);
      return;
    }
    const controller = new AbortController();
    setSearching(true);
    void listAgents({ state: "inactive", name_prefix: trimmedSearch, limit: pageSize }, controller.signal).then(
      (page) => {
        if (controller.signal.aborted) return;
        setSearchMatches(page.agents);
        setSearching(false);
      },
      () => {
        if (controller.signal.aborted) return;
        setSearching(false);
      },
    );
    return () => {
      controller.abort();
    };
  }, [canSearchServer, trimmedSearch]);

  const loadMore = useCallback(() => {
    fetchPage(next);
  }, [fetchPage, next]);

  const retry = useCallback(() => {
    fetchPage(errorCursor ?? undefined);
  }, [errorCursor, fetchPage]);

  const reload = useCallback(() => {
    if (loaded) {
      setLoaded(false);
    }
  }, [loaded]);

  const agents = useMemo(() => mergeAgents(pages, searchMatches), [pages, searchMatches]);

  return {
    agents,
    hasMore: next !== undefined,
    loading: loading || searching,
    error: errorCursor !== undefined,
    loadMore,
    retry,
    reload,
  };
}
