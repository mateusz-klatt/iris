import { useEffect, useState } from "react";

import { second } from "./timeLeft";

/** The time, read again every second while something on the page counts down. */
export function useNow(counting: boolean): number {
  const [now, setNow] = useState(() => Date.now());

  useEffect(() => {
    if (!counting) {
      return undefined;
    }
    const timer = window.setInterval(() => setNow(Date.now()), second);
    return () => window.clearInterval(timer);
  }, [counting]);

  return now;
}
