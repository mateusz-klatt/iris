import { useCallback, useEffect, useMemo, useRef, useState, type Dispatch, type RefObject, type SetStateAction } from "react";
import { listAgents, type Agent } from "./api";

const pageSize = 100;

interface PageRetry {
  cursor: string | undefined;
  count: number;
}

function isAbort(error: unknown): boolean {
  return error instanceof Error && error.name === "AbortError";
}

function mergeAgents(base: Agent[], incoming: Agent[]): Agent[] {
  if (incoming.length === 0) return base;
  const seen = new Set(base.map((item) => item.id));
  const added = incoming.filter((item) => !seen.has(item.id));
  return added.length === 0 ? base : [...base, ...added];
}

function runPages(options: {
  controllerRef: RefObject<AbortController | null>;
  loadedCountRef: RefObject<number>;
  prefix?: string;
  startCursor: string | undefined;
  pageCount: number;
  setItems: Dispatch<SetStateAction<Agent[]>>;
  setNext: Dispatch<SetStateAction<string | undefined>>;
  setLoaded?: Dispatch<SetStateAction<boolean>>;
  setLoading: Dispatch<SetStateAction<boolean>>;
  setErrorRetry: Dispatch<SetStateAction<PageRetry | undefined>>;
  clearOnInitialError?: boolean;
}): AbortController {
  options.controllerRef.current?.abort();
  const controller = new AbortController();
  options.controllerRef.current = controller;
  options.setLoading(true);
  options.setErrorRetry(undefined);
  void (async () => {
    let cursor = options.startCursor;
    let collected: Agent[] = [];
    let fetched = 0;
    try {
      for (let step = 0; step < options.pageCount; step++) {
        const page = await listAgents(
          {
            state: "inactive",
            limit: pageSize,
            ...(options.prefix === undefined ? {} : { name_prefix: options.prefix }),
            ...(cursor === undefined ? {} : { before: cursor }),
          },
          controller.signal,
        );
        if (controller.signal.aborted) return;
        collected = mergeAgents(collected, page.agents);
        fetched += 1;
        cursor = page.next;
        if (cursor === undefined) break;
      }
      if (options.startCursor === undefined) {
        options.setItems(collected);
        options.loadedCountRef.current = fetched;
      } else {
        options.setItems((current) => mergeAgents(current, collected));
        options.loadedCountRef.current += fetched;
      }
      options.setNext(cursor);
      options.setLoaded?.(true);
      options.setLoading(false);
    } catch (error: unknown) {
      if (controller.signal.aborted) return;
      if (!isAbort(error)) {
        if (options.clearOnInitialError && options.startCursor === undefined) {
          options.setItems([]);
          options.setNext(undefined);
          options.loadedCountRef.current = 0;
        }
        options.setErrorRetry({ cursor: options.startCursor, count: options.pageCount });
      }
      options.setLoading(false);
    }
  })();
  return controller;
}

export interface InactiveAgentsState {
  agents: Agent[];
  hasMore: boolean;
  loading: boolean;
  error: boolean;
  loadMore: () => void;
  retry: () => void;
  reload: () => void;
  /** Keeps those of the named agents that the search has found, for when the search ends. */
  keep: (ids: readonly string[]) => void;
}

/**
 * Loads omitted inactive agents on demand from `GET /v1/ui/agents?state=inactive` (#778).
 * When more pages remain on the hub, also queries and pages by `name_prefix` for the active
 * search term so large fleets stay searchable without fetching every page upfront.
 *
 * A recipient that only a search found would leave the list with that search and couldn't be sent to.
 * So the picker names its choice in `keep` at the click. Nothing else may call it: a member's untouched
 * reply writes a draft whenever this list changes, so a list that followed the drafts would never settle.
 */
export function useInactiveAgents(enabled: boolean, hasHidden: boolean, searchQuery: string): InactiveAgentsState {
  const [pages, setPages] = useState<Agent[]>([]);
  const [next, setNext] = useState<string | undefined>(undefined);
  const [loaded, setLoaded] = useState(false);
  const [loading, setLoading] = useState(false);
  const [errorRetry, setErrorRetry] = useState<PageRetry | undefined>(undefined);
  const [searchMatches, setSearchMatches] = useState<Agent[]>([]);
  const [searchNext, setSearchNext] = useState<string | undefined>(undefined);
  const [searching, setSearching] = useState(false);
  const [searchErrorRetry, setSearchErrorRetry] = useState<PageRetry | undefined>(undefined);
  const [kept, setKept] = useState<Agent[]>([]);
  const pageControllerRef = useRef<AbortController | null>(null);
  const searchControllerRef = useRef<AbortController | null>(null);
  const pagesLoadedRef = useRef(0);
  const searchPagesLoadedRef = useRef(0);

  const fetchPages = useCallback((cursor: string | undefined, count: number) => runPages({
    controllerRef: pageControllerRef,
    loadedCountRef: pagesLoadedRef,
    startCursor: cursor,
    pageCount: count,
    setItems: setPages,
    setNext,
    setLoaded,
    setLoading,
    setErrorRetry,
  }), []);

  const fetchSearch = useCallback((prefix: string, cursor: string | undefined, count: number) => runPages({
    controllerRef: searchControllerRef,
    loadedCountRef: searchPagesLoadedRef,
    prefix,
    startCursor: cursor,
    pageCount: count,
    setItems: setSearchMatches,
    setNext: setSearchNext,
    setLoading: setSearching,
    setErrorRetry: setSearchErrorRetry,
    clearOnInitialError: true,
  }), []);

  useEffect(() => () => {
    pageControllerRef.current?.abort();
    searchControllerRef.current?.abort();
  }, []);

  useEffect(() => {
    if (!hasHidden) {
      pageControllerRef.current?.abort();
      searchControllerRef.current?.abort();
      pagesLoadedRef.current = 0;
      searchPagesLoadedRef.current = 0;
      setPages([]);
      setNext(undefined);
      setLoaded(false);
      setLoading(false);
      setErrorRetry(undefined);
      setSearchMatches([]);
      setSearchNext(undefined);
      setSearching(false);
      setSearchErrorRetry(undefined);
      setKept([]);
    }
  }, [hasHidden]);

  useEffect(() => {
    if (!enabled || !hasHidden || loaded) return;
    const controller = fetchPages(undefined, 1);
    return () => {
      controller.abort();
    };
  }, [enabled, fetchPages, hasHidden, loaded]);

  const trimmedSearch = searchQuery.trim();
  const canSearchServer = enabled && hasHidden && next !== undefined && trimmedSearch !== "";

  useEffect(() => {
    if (!canSearchServer) {
      searchControllerRef.current?.abort();
      searchPagesLoadedRef.current = 0;
      setSearchMatches([]);
      setSearchNext(undefined);
      setSearching(false);
      setSearchErrorRetry(undefined);
      return;
    }
    searchPagesLoadedRef.current = 0;
    setSearchMatches([]);
    setSearchNext(undefined);
    const controller = fetchSearch(trimmedSearch, undefined, 1);
    return () => {
      controller.abort();
    };
  }, [canSearchServer, fetchSearch, trimmedSearch]);

  const loadMore = useCallback(() => {
    if (canSearchServer && searchNext !== undefined) {
      fetchSearch(trimmedSearch, searchNext, 1);
      return;
    }
    fetchPages(next, 1);
  }, [canSearchServer, fetchPages, fetchSearch, next, searchNext, trimmedSearch]);

  const retry = useCallback(() => {
    if (errorRetry !== undefined) {
      fetchPages(errorRetry.cursor, errorRetry.count);
    }
    if (searchErrorRetry !== undefined) {
      fetchSearch(trimmedSearch, searchErrorRetry.cursor, searchErrorRetry.count);
    }
  }, [errorRetry, fetchPages, fetchSearch, searchErrorRetry, trimmedSearch]);

  const reload = useCallback(() => {
    if (!loaded) return;
    fetchPages(undefined, pagesLoadedRef.current);
    if (canSearchServer) {
      fetchSearch(trimmedSearch, undefined, Math.max(1, searchPagesLoadedRef.current));
    }
  }, [canSearchServer, fetchPages, fetchSearch, loaded, trimmedSearch]);

  const keep = useCallback((ids: readonly string[]) => {
    setKept((current) => mergeAgents(current, searchMatches.filter((agent) => ids.includes(agent.id))));
  }, [searchMatches]);

  const agents = useMemo(() => mergeAgents(mergeAgents(pages, searchMatches), kept), [kept, pages, searchMatches]);

  return {
    agents,
    hasMore: next !== undefined,
    loading: loading || searching,
    error: errorRetry !== undefined || searchErrorRetry !== undefined,
    loadMore,
    retry,
    reload,
    keep,
  };
}
