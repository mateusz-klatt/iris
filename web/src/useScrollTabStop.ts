import { useCallback, useState, type RefCallback } from "react";

/**
 * Makes a scroll container a tab stop only while its content overflows it. Safari does not let the
 * keyboard reach a scroll container without a tabindex, and a container with nothing to scroll
 * needs no stop. The children are observed too, because they can grow while the container does not.
 */
export function useScrollTabStop<T extends HTMLElement>(): { ref: RefCallback<T>; tabStop: 0 | undefined } {
  const [overflows, setOverflows] = useState(false);
  const ref = useCallback((container: T) => {
    const observer = new ResizeObserver(() => {
      setOverflows(container.scrollWidth > container.clientWidth || container.scrollHeight > container.clientHeight);
    });
    for (const element of [container, ...container.children]) observer.observe(element);
    return () => observer.disconnect();
  }, []);
  return { ref, tabStop: overflows ? 0 : undefined };
}
