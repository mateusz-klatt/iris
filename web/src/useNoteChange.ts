import { useEffect, useRef, useState } from "react";

import { refusalOf } from "./handoffRefusals";

/**
 * Runs one request at a time. An answer that arrives after the component has gone is dropped, so it
 * can't take the reader to another page. Nothing is sent again by itself.
 */
export function useNoteChange() {
  const [busy, setBusy] = useState(false);
  const [failure, setFailure] = useState<{ error: unknown } | null>(null);
  const mounted = useRef(true);
  useEffect(() => {
    mounted.current = true;
    return () => { mounted.current = false; };
  }, []);

  /** onMoved takes a refusal that says that the data has changed since the person read it. */
  const run = async <T>(request: () => Promise<T>, onDone: (answer: T) => void, onMoved?: () => void): Promise<void> => {
    setBusy(true);
    setFailure(null);
    const finish = await request().then((answer) => () => onDone(answer), (error: unknown) => () => {
      if (onMoved !== undefined && ["conflict", "stale_generation"].includes(String(refusalOf(error).code))) {
        onMoved();
      } else {
        setFailure({ error });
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
