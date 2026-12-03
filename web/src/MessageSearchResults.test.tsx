import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { expect, it, vi } from "vitest";

import type { MessageSearchHit } from "./api";
import { MessageSearchResults } from "./MessageSearchResults";

const first: MessageSearchHit = {
  message_id: "ms_first",
  thread_id: "ms_root",
  subject: "Rollout check",
  snippet: "Earlier decision about the release.",
  created_at: "2026-11-06T10:05:00Z",
};
const second: MessageSearchHit = {
  ...first,
  message_id: "ms_second",
  snippet: "Final decision about the release.",
};

it("opens the exact hit with pointer and keyboard and highlights only that message", async () => {
  const user = userEvent.setup();
  const open = vi.fn();
  render(<MessageSearchResults results={[first, second]} selectedMessageId={second.message_id} onOpenMessage={open} />);

  const [firstButton, secondButton] = screen.getAllByRole("button", { name: "Open message: Rollout check" });
  expect(firstButton).not.toHaveAttribute("aria-current");
  expect(secondButton).toHaveAttribute("aria-current", "true");
  expect(firstButton).toHaveAccessibleDescription(expect.stringContaining(first.snippet));
  expect(secondButton).toHaveAccessibleDescription(expect.stringContaining(second.snippet));

  await user.click(firstButton!);
  await user.tab();
  expect(secondButton).toHaveFocus();
  await user.keyboard("{Enter}");
  expect(open.mock.calls).toEqual([[first, firstButton], [second, secondButton]]);
});

it("renders an untrusted snippet literally beside the subject and timestamp", () => {
  const snippet = "<a href='https://example.test/'>HTML</a> [Markdown](https://example.test/)";
  const hit = { ...first, snippet };
  render(<MessageSearchResults results={[hit]} onOpenMessage={() => {}} />);

  const button = screen.getByRole("button", { name: "Open message: Rollout check" });
  expect(within(button).getByText(hit.subject)).toBeVisible();
  expect(within(button).getByText(snippet, { exact: true })).toBeVisible();
  expect(within(button).queryByRole("link")).toBeNull();
  const date = new Intl.DateTimeFormat("en", { dateStyle: "medium", timeStyle: "short" }).format(new Date(hit.created_at));
  expect(within(button).getByText(date)).toHaveAttribute("datetime", hit.created_at);
});

it("shows an empty state without any message buttons", () => {
  render(<MessageSearchResults results={[]} onOpenMessage={() => {}} />);
  expect(screen.getByRole("heading", { name: "No matching messages." })).toBeVisible();
  expect(screen.queryByRole("button")).toBeNull();
});
