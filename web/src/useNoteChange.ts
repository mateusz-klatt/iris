import { useEffect, useRef, useState } from "react";

import { mayHaveChanged, mayHaveLostAccess, refusalOf } from "./handoffRefusals";

interface RefusalHandlers {
  /** Takes a refusal that says that the data has changed since the person read it. */
  onMoved?: () => void;
  /** Called when the hub was restored, so that what the person checked can't be sent any more. */
  onRestored?: () => void;
  /** Called after a failure that leaves open whether the change was made. The page then reads before anything is sent again. */
  onUnsure?: () => void;
}

/**
 * Runs one request at a time. An answer that arrives after the component has gone is dropped, so it
 * can't take the reader to another page. Nothing is sent again by itself.
 *
 * onLost is called after a refusal that can mean that the person may no longer read what the page
 * shows. The page then reads it again, and the answer decides what stays.
 */
export function useNoteChange(onLost?: () => void) {
  const [busy, setBusy] = useState(false);
  const [failure, setFailure] = useState<{ error: unknown } | null>(null);
  const mounted = useRef(true);
  useEffect(() => {
    mounted.current = true;
    return () => { mounted.current = false; };
  }, []);

  const run = async <T>(request: () => Promise<T>, onDone: (answer: T) => void, { onMoved, onRestored, onUnsure }: RefusalHandlers = {}): Promise<void> => {
    setBusy(true);
    setFailure(null);
    const finish = await request().then((answer) => () => onDone(answer), (error: unknown) => () => {
      const code = String(refusalOf(error).code);
      if (onMoved !== undefined && ["conflict", "stale_generation"].includes(code)) {
        onMoved();
        return;
      }
      setFailure({ error });
      if (code === "stale_stream") {
        onRestored?.();
      }
      if (mayHaveLostAccess(error)) {
        onLost?.();
      }
      if (mayHaveChanged(error)) {
        onUnsure?.();
      }
    });
    if (mounted.current) {
      setBusy(false);
      finish();
    }
  };
  return { busy, failure, run, clear: () => setFailure(null) };
}

export type NoteChange = ReturnType<typeof useNoteChange>;
