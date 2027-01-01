import { useEffect, useState } from "react";

interface Asked {
  /** Where the page starts. Absent for the first one. */
  before?: string;
}

interface Held<Page> {
  /** The request that was answered last. */
  asked: Asked | null;
  pages: Page[];
  failure: { error: unknown } | null;
}

/**
 * Reads the first page at once and others when they are asked for. Nothing is read again by itself.
 * A new request ends the one before it. If the first page is refused, no page stays on screen,
 * because the reader may have lost access. If a later one fails, those already shown stay.
 *
 * read keeps its identity for as long as the component is mounted: use a key for another list.
 */
export function useNotePages<Page>(read: (before: string | undefined, signal: AbortSignal) => Promise<Page>) {
  const [asked, setAsked] = useState<Asked>({});
  const [held, setHeld] = useState<Held<Page>>({ asked: null, pages: [], failure: null });
  useEffect(() => {
    const controller = new AbortController();
    void read(asked.before, controller.signal).then(
      (page) => ({ pages: [page], failure: null }),
      (error: unknown) => ({ pages: [], failure: { error } }),
    ).then(({ pages, failure }) => {
      if (!controller.signal.aborted) {
        setHeld((current) => ({ asked, pages: asked.before === undefined ? pages : [...current.pages, ...pages], failure }));
      }
    });
    return () => controller.abort();
  }, [asked, read]);
  return {
    pages: held.pages,
    failure: held.failure,
    busy: held.asked !== asked,
    refresh: () => setAsked({}),
    more: (before: string) => setAsked({ before }),
    retry: () => setAsked({ ...asked }),
  };
}
