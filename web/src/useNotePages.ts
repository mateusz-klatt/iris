import { useCallback, useEffect, useRef, useState, type RefObject } from "react";

import { ApiError } from "./api";
import { focusLost } from "./focusLost";
import { refusalOf } from "./handoffRefusals";

/** What a page says about the state that the hub answered from. */
interface Basis {
  /** A restored hub has another one. */
  stream: string;
  /** Where the time starts that the hub answers for, on a page that says it. Older versions go when it moves. */
  earliest?: string;
}

interface Asked {
  /** Where the page starts, and the basis of the pages before it. Absent for the first one. */
  after?: Basis & { before: string };
  /** Set when the reader may have lost access, or when what is shown may have been deleted. Then only an answer keeps it. */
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
 * the first new row, or else to the heading. WebKit blurs a disabled button only on the next
 * frame, after a fast answer has enabled it again, so a button for another page still has focus.
 */
export function landFocus(section: HTMLElement): void {
  if (focusLost(section) || document.activeElement === section.querySelector("[data-more]")) {
    (section.querySelector<HTMLElement>("[data-retry]") ?? section.querySelector<HTMLElement>("[data-new]") ?? section.querySelector("h2")!).focus();
  }
}

/**
 * Reads the first page at once and others when they are asked for. Nothing is read again by itself,
 * with one exception: a later page can show that the hub answers from another state than it did for
 * the pages before. Then those pages go at once, because they can hold what the hub no longer
 * gives, and the reading starts again from the first page. A new request ends the one before it.
 * What is shown stays after a failure that will pass, unless the page had a reason to doubt it (see
 * recheck). After any other refusal it goes, because the reader may have lost access.
 *
 * read and moved keep their identity for as long as the component is mounted: use a key for another list.
 */
export function useNotePages<Page extends Basis>(
  section: RefObject<HTMLElement | null>,
  read: (before: string | undefined, signal: AbortSignal) => Promise<Page>,
  /** Called when the reading starts again by itself, for what the page shows beside these pages. */
  moved?: () => void,
) {
  const [asked, setAsked] = useState<Asked>({});
  const [held, setHeld] = useState<Held<Page>>({ asked: null, pages: [], failure: null });
  const running = useRef<AbortController>(null);
  useEffect(() => {
    const controller = new AbortController();
    running.current = controller;
    const { after } = asked;
    void read(after?.before, controller.signal).then((page) => () => {
      if (after !== undefined && (after.stream !== page.stream || after.earliest !== page.earliest)) {
        // The hub was restored, or versions have gone since the pages before. The request counts as
        // answered, so that the focus lands on the heading when the rows go.
        setHeld({ asked, pages: [], failure: null });
        setAsked({});
        moved?.();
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
  }, [asked, read, moved]);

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
  const refresh = useCallback(() => {
    // The effect ends the request before only after the next render. Its answer can come in between,
    // and would bring back what forget has just taken away.
    running.current!.abort();
    setAsked({});
  }, []);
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
    /** Reads again from the first page. What is shown stays until the answer. It keeps its identity. */
    refresh,
    /**
     * Reads again after a refusal that can mean that the reader has lost access, or after a deletion
     * that may have been made. Only an answer of the hub keeps what is shown: it goes also after a
     * failure that will pass.
     */
    recheck: () => setAsked({ doubted: true }),
    /**
     * Takes away what is shown, for a page that has learnt in another way that the reader may have
     * lost access. Only a new answer of the hub shows something again.
     */
    forget: () => setHeld((current) => ({ ...current, pages: [] })),
    more: (before: string) => setAsked({ after: { before, stream: last!.stream, earliest: last!.earliest } }),
    /**
     * Asks for the same page again if the failure will pass. After a refusal it starts over: no page
     * is left to add to, and a cursor stops working when the note that it names is deleted. Only for
     * a page that shows a failure.
     */
    retry: () => passes(held.failure!.error) ? setAsked({ ...asked }) : refresh(),
  };
}
