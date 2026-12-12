import { useCallback, useLayoutEffect, useRef, useState, type RefCallback } from "react";

/**
 * Makes a scroll container a tab stop only while its content overflows it. Safari does not let the
 * keyboard reach a scroll container without a tabindex, and a container with nothing to scroll
 * needs no stop. A container that has focus stays a stop until it loses it, because a browser takes
 * the focus away from an element that stops being focusable.
 */
export function useScrollTabStop<T extends HTMLElement>(): { ref: RefCallback<T>; tabStop: 0 | undefined } {
  const [isStop, setIsStop] = useState(false);
  const mounted = useRef<T>(null);
  const measure = useCallback(() => {
    const container = mounted.current;
    if (container === null) return;
    setIsStop(container.scrollWidth > container.clientWidth || container.scrollHeight > container.clientHeight
      || container === document.activeElement);
  }, []);
  const ref = useCallback((container: T) => {
    mounted.current = container;
    // The children are observed too, because they can grow while the container does not.
    const observer = new ResizeObserver(measure);
    for (const element of [container, ...container.children]) observer.observe(element);
    container.addEventListener("blur", measure);
    return () => {
      mounted.current = null;
      observer.disconnect();
      container.removeEventListener("blur", measure);
    };
  }, [measure]);
  // New content can overflow without resizing any box that is observed, as in a code block.
  useLayoutEffect(measure);
  return { ref, tabStop: isStop ? 0 : undefined };
}
