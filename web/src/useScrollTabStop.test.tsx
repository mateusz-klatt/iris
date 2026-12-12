import { act, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { useScrollTabStop } from "./useScrollTabStop";

function Container({ text = "one" }: { text?: string }) {
  const { ref, tabStop } = useScrollTabStop<HTMLUListElement>();
  return <ul ref={ref} tabIndex={tabStop}><li>{text}</li></ul>;
}

const observed: Element[] = [];
const disconnect = vi.fn();
let resize = () => {};

beforeEach(() => {
  observed.length = 0;
  disconnect.mockClear();
  vi.stubGlobal("ResizeObserver", class {
    constructor(report: () => void) { resize = report; }
    observe(element: Element) { observed.push(element); }
    disconnect = disconnect;
  });
});
afterEach(() => { vi.unstubAllGlobals(); });

/** Gives an element a size, which jsdom never does. */
function size(element: Element, property: string, value: number) {
  Object.defineProperty(element, property, { configurable: true, value });
}

it.each([["scrollWidth", "clientWidth"], ["scrollHeight", "clientHeight"]])(
  "is a tab stop only while its %s exceeds its %s", (content, box) => {
    const { unmount } = render(<Container />);
    const list = screen.getByRole("list");
    expect(observed).toEqual([list, screen.getByRole("listitem")]);
    size(list, box, 100);
    size(list, content, 101);
    act(() => resize());
    expect(list).toHaveAttribute("tabindex", "0");

    size(list, content, 100);
    act(() => resize());
    expect(list).not.toHaveAttribute("tabindex");

    unmount();
    expect(disconnect).toHaveBeenCalledOnce();
  },
);

it("measures new content that resizes nothing it observes", () => {
  const { rerender } = render(<Container />);
  const list = screen.getByRole("list");
  size(list, "scrollWidth", 900);
  rerender(<Container text="a much longer line" />);
  expect(list).toHaveAttribute("tabindex", "0");

  size(list, "scrollWidth", 0);
  rerender(<Container />);
  expect(list).not.toHaveAttribute("tabindex");
});

it("keeps the focus when its content starts to fit, and stops being a stop after it", () => {
  render(<Container />);
  const list = screen.getByRole("list");
  size(list, "scrollWidth", 900);
  act(() => resize());
  list.focus();
  size(list, "scrollWidth", 0);
  act(() => resize());
  expect(list).toHaveFocus();
  expect(list).toHaveAttribute("tabindex", "0");

  act(() => list.blur());
  expect(list).not.toHaveAttribute("tabindex");
});
