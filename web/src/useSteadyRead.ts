import { useCallback, useEffect, useRef } from "react";

/**
 * Runs read at once, again after each new revision, and whenever the returned function is called,
 * but never twice at a time. A new revision does not abort a read in flight: the read can take
 * longer than the hub takes to change again, and aborting it each time would mean that its answer
 * never arrives. It runs once more when it ends if the revision moved meanwhile. Another read, null
 * or unmounting does abort it.
 *
 * read keeps its identity for as long as it asks for the same thing, and handles its own errors.
 */
export function useSteadyRead(read: ((signal: AbortSignal) => Promise<void>) | null, revision: number): () => void {
  const latest = useRef(revision);
  // The effect of read below sets this. On the first render it runs after the effect of revision,
  // and then makes the first read itself, so there is nothing to read again yet.
  const readAgain = useRef(() => {});
  useEffect(() => {
    latest.current = revision;
    readAgain.current();
  }, [revision]);
  useEffect(() => {
    if (read === null) {
      return undefined;
    }
    const controller = new AbortController();
    let running = false;
    const load = () => {
      running = true;
      const asked = latest.current;
      void read(controller.signal).then(() => {
        running = false;
        if (!controller.signal.aborted && latest.current !== asked) {
          load();
        }
      });
    };
    readAgain.current = () => {
      if (!running) {
        load();
      }
    };
    load();
    return () => {
      controller.abort();
      readAgain.current = () => {};
    };
  }, [read]);
  return useCallback(() => readAgain.current(), []);
}
