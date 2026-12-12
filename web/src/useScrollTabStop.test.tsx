import { act, render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";

import { useScrollTabStop } from "./useScrollTabStop";

function Container() {
  const { ref, tabStop } = useScrollTabStop<HTMLUListElement>();
  return <ul ref={ref} tabIndex={tabStop}><li>one</li></ul>;
}

it.each([["scrollWidth", "clientWidth"], ["scrollHeight", "clientHeight"]] as const)(
  "is a tab stop only while its %s exceeds its %s", (content, box) => {
    const observed: Element[] = [];
    const disconnect = vi.fn();
    let resize = () => {};
    vi.stubGlobal("ResizeObserver", class {
      constructor(report: () => void) { resize = report; }
      observe(element: Element) { observed.push(element); }
      disconnect = disconnect;
    });
    const { unmount } = render(<Container />);
    const list = screen.getByRole("list");
    expect(observed).toEqual([list, screen.getByRole("listitem")]);
    Object.defineProperty(list, box, { value: 100 });

    Object.defineProperty(list, content, { configurable: true, value: 101 });
    act(() => resize());
    expect(list).toHaveAttribute("tabindex", "0");

    Object.defineProperty(list, content, { configurable: true, value: 100 });
    act(() => resize());
    expect(list).not.toHaveAttribute("tabindex");

    unmount();
    expect(disconnect).toHaveBeenCalledOnce();
    vi.unstubAllGlobals();
  },
);
