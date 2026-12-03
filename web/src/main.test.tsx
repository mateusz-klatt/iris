import { act, screen } from "@testing-library/react";
import { http, HttpResponse } from "msw";
import { createRoot } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { server } from "./test/server";

vi.mock("react-dom/client", { spy: true });

beforeEach(() => {
  vi.resetModules();
  vi.mocked(createRoot).mockClear();
});

afterEach(() => {
  document.getElementById("root")?.remove();
  delete document.documentElement.dataset.flagPolyfill;
  vi.restoreAllMocks();
});

it("mounts the sign-in screen in the document root and enables the flag font when needed", async () => {
  const rootElement = document.createElement("div");
  rootElement.id = "root";
  document.body.append(rootElement);
  server.use(http.get("*/v1/ui/session", () => new HttpResponse(null, { status: 401 })));
  const context = {
    clearRect() {},
    fillText() {},
    scale() {},
    getImageData: vi.fn()
      .mockReturnValueOnce({ data: [1, 1, 1, 1] })
      .mockReturnValueOnce({ data: [1, 1, 1, 1] })
      .mockReturnValueOnce({ data: [2, 2, 2, 2] })
      .mockReturnValueOnce({ data: [3, 3, 3, 3] }),
  };
  vi.spyOn(HTMLCanvasElement.prototype, "getContext")
    .mockReturnValue(context as unknown as CanvasRenderingContext2D);
  try {
    await act(async () => { await import("./main"); });
    const heading = await screen.findByRole("heading", { name: "Sign in to Iris" });
    expect(heading).toBeVisible();
    expect(rootElement).toContainElement(heading);
    expect(document.documentElement).toHaveAttribute("data-flag-polyfill", "true");
  } finally {
    act(() => vi.mocked(createRoot).mock.results[0]?.value.unmount());
  }
});

it("fails with a clear error if the document has no root element", async () => {
  vi.spyOn(HTMLCanvasElement.prototype, "getContext").mockReturnValue(null);
  await expect(import("./main")).rejects.toThrow("Missing #root element");
  expect(createRoot).not.toHaveBeenCalled();
});
