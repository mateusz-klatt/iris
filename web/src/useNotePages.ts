import { useCallback, useEffect, useRef, useState, type RefObject } from "react";

import { ApiError } from "./api";
import { focusLost } from "./focusLost";
import { refusalOf } from "./handoffRefusals";

interface Asked {
  /** Where the page starts, and the stream of the pages before it. Absent for the first one. */
  after?: { before: string; stream: string };
  /** Set after a refusal that can mean that the reader has lost access. Then only an answer keeps what is shown. */
  doubted?: boolean;
}

interface Held<Page> {
  /** The request that was answered last. */
  asked: Asked | null;
  pages: Page[];
  failure: { error: unknown } | null;
}

/** Whether a failure says nothing about the reader's access or about the data. */
function passes(error: unknown): boolean {
  return !(error instanceof ApiError) || error.status >= 500;
}

/**
 * Moves the focus that a removed or disabled control has lost: to the button that tries again, to
 * the first new row, or else to the heading.
 */
export function landFocus(section: HTMLElement): void {
  if (focusLost(section)) {
    (section.querySelector<HTMLElement>("[data-retry]") ?? section.querySelector<HTMLElement>("[data-new]") ?? section.querySelector("h2")!).focus();
  }
}

/**
 * Reads the first page at once and others when they are asked for. Nothing is read again by itself,
 * except from the first page when a later one comes from another stream. A new request ends the one
 * before it. What is shown stays after a failure that will pass, unless a refusal has put the
 * reader's access in doubt. After any other refusal it goes, because the reader may have lost access.
 *
 * read keeps its identity for as long as the component is mounted: use a key for another list.
 */
export function useNotePages<Page extends { stream: string }>(
  section: RefObject<HTMLElement | null>,
  read: (before: string | undefined, signal: AbortSignal) => Promise<Page>,
) {
  const [asked, setAsked] = useState<Asked>({});
  const [held, setHeld] = useState<Held<Page>>({ asked: null, pages: [], failure: null });
  useEffect(() => {
    const controller = new AbortController();
    const { after } = asked;
    void read(after?.before, controller.signal).then((page) => () => {
      if (after !== undefined && after.stream !== page.stream) {
        setAsked({});
      } else {
        setHeld((current) => ({ asked, pages: after === undefined ? [page] : [...current.pages, page], failure: null }));
      }
    }, (error: unknown) => () => {
      setHeld((current) => ({ asked, pages: passes(error) && !asked.doubted ? current.pages : [], failure: { error } }));
    }).then((finish) => {
      if (!controller.signal.aborted) {
        finish();
      }
    });
    return () => controller.abort();
  }, [asked, read]);

  // The first answer follows no action of the reader, so it leaves the focus alone.
  const first = useRef<Asked | null>(null);
  useEffect(() => {
    if (first.current === null) {
      first.current = held.asked;
    } else {
      landFocus(section.current!);
    }
  }, [held.asked, section]);

  const last = held.pages.at(-1);
  const busy = held.asked !== asked;
  const refresh = () => setAsked({});
  const forget = useCallback(() => setHeld((current) => ({ ...current, pages: [] })), []);
  return {
    pages: held.pages,
    last,
    /** Absent while a request runs, so that the same failure is announced again after a new attempt. */
    failure: busy ? null : held.failure,
    /** The failure that was answered last, also while a request runs. */
    lastFailure: held.failure,
    /**
     * Whether the last answer may mean that the reader has lost access. `bad_request` doesn't: the
     * hub gives it for a cursor that no longer works, and for a route that it has yet to serve.
     */
    lost: !busy && held.failure !== null && !passes(held.failure.error) && refusalOf(held.failure.error).code !== "bad_request",
    busy,
    refresh,
    /**
     * Reads again after a refusal that can mean that the reader has lost access. Only an answer of
     * the hub keeps what is shown: it goes also after a failure that will pass.
     */
    recheck: () => setAsked({ doubted: true }),
    /**
     * Takes away what is shown, for a page that has learnt in another way that the reader may have
     * lost access. Only a new answer of the hub shows something again. It keeps its identity.
     */
    forget,
    more: (before: string) => setAsked({ after: { before, stream: last!.stream } }),
    /**
     * Asks for the same page again if the failure will pass. After a refusal it starts over: no page
     * is left to add to, and a cursor stops working when the handoff that it names is deleted. Only
     * for a page that shows a failure.
     */
    retry: () => passes(held.failure!.error) ? setAsked({ ...asked }) : refresh(),
  };
}
