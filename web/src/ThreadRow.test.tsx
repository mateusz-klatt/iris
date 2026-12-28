import { cleanup, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";

import type { MessageAuthor, Person, Repository, ThreadSummary } from "./api";
import { formatWhen, formatWhenShort } from "./i18n";
import { ThreadRow } from "./ThreadRow";

const iris: Repository = { id: "rp_iris", name: "iris", aliases: [] };
const sample: Repository = { id: "rp_sample", name: "sample", aliases: [] };
const anna: MessageAuthor = { sender_account_id: "ca_anna", sender_username: "anna", sender_display_name: "Anna" };
const bob: MessageAuthor = { sender_account_id: "ca_bob", sender_username: "bob", sender_display_name: "" };
const carol: Person = { id: "ca_carol", username: "carol", display_name: "Carol" };

function show(fields: Partial<ThreadSummary>, { participant = "", repositories = [iris], repositoryId = "" } = {}) {
  const item: ThreadSummary = { id: "ms_root", subject: "Rollout", participants: ["human", "claude-host"], count: 3, last_at: "2026-11-06T10:05:00Z", unread: 0, ...fields };
  const onOpen = vi.fn();
  render(<ThreadRow item={item} repositories={repositories} repositoryId={repositoryId} participant={participant} selected={false} onOpen={onOpen} />);
  const row = screen.getByRole("button", { name: /Open thread: Rollout$/ });
  return { row, onOpen, line: (name: "origin" | "participants") => row.querySelector(`.thread-${name}`)?.textContent };
}

describe("a conversation in the list", () => {
  it("names two of the others and counts the rest", () => {
    const participants = ["human", "claude-one", "codex-two", "kimi-three", "claude-four"];
    const { line } = show({ participants, last_message: { sender: "claude-one" } });
    expect(line("participants")).toBe("human, codex-two+2");
  });

  it("leaves out the agent that the whole list is about", () => {
    const { line } = show({ participants: ["human", "claude-one", "codex-two"], last_message: { sender: "claude-one" } }, { participant: "human" });
    expect(line("participants")).toBe("codex-two");
  });

  it("puts people first, and replaces the shared address with those who wrote under it", () => {
    const { line } = show({ authors: [anna, bob], people: [{ id: "ca_anna", username: "anna", display_name: "Anna" }, carol], last_message: { sender: "human", ...anna } });
    expect(line("participants")).toBe("bob, Carol+1");
  });

  it("names a person once who both writes and is written to", () => {
    const { line } = show({ participants: ["human"], authors: [anna], people: [{ id: "ca_anna", username: "anna", display_name: "Anna" }, carol] });
    expect(line("participants")).toBe("Anna, Carol");
  });

  it.each([
    [{ sender: "claude-host", label: "Reviewer" }, "claude-host agent label: Reviewer"],
    [{ sender: "human", ...anna }, "Anna"],
    [{ sender: "human", ...bob }, "bob"],
    [{ sender: "human", ...anna, sender_connector: "ChatGPT" }, "Anna via ChatGPT"],
    [{ sender: "human", ...bob, sender_connector: "ChatGPT" }, "bob via ChatGPT"],
  ])("says who wrote last: %o", (last, shown) => {
    expect(show({ last_message: last }).line("origin")).toBe(`3 messageslast: ${shown}`);
  });

  it("names the project, with its ID where the name repeats", () => {
    expect(show({ repository_id: "rp_iris" }).line("origin")).toBe("iris3 messages");
    cleanup();
    expect(show({ repository_id: "rp_iris" }, { repositories: [iris, { ...iris, id: "rp_fork" }] }).line("origin")).toBe("iris · rp_iris3 messages");
    cleanup();
    // An older hub names none, and an account may have lost its access since.
    expect(show({}).line("origin")).toBe("3 messages");
    cleanup();
    expect(show({ repository_id: "rp_gone" }).line("origin")).toBe("3 messages");
  });

  it("says why a conversation of another project is in the list", () => {
    const repositories = [iris, sample];
    const badge = () => document.querySelector(".thread-related")?.textContent;
    const { row, line } = show({ repository_id: "rp_sample", participants: ["claude-host"], last_message: { sender: "claude-host" } }, { repositories, repositoryId: "rp_iris" });
    expect(line("origin")).toMatch(/^sample/);
    expect(row.querySelector(".thread-row-bottom")).toHaveTextContent(/^Also related to iris$/);
    cleanup();
    // Its own project needs no reason, and neither does the list of all of them.
    show({ repository_id: "rp_iris" }, { repositories, repositoryId: "rp_iris" });
    expect(badge()).toBeUndefined();
    cleanup();
    show({ repository_id: "rp_sample" }, { repositories });
    expect(badge()).toBeUndefined();
    cleanup();
    // This account can't read the project where it began, so the row names none that would need a reason.
    show({}, { repositories, repositoryId: "rp_iris" });
    expect(badge()).toBeUndefined();
  });

  it("marks mail to the reader whether or not they have read it, and shared mail only while it is unread", () => {
    const unread = show({ unread: 2, to_you: { count: 3, unread: 1 } }).row;
    expect(unread).toHaveAttribute("data-unread", "yes");
    expect(within(unread).getByText("To you: 1 unread")).toHaveAttribute("data-unread", "yes");
    expect(within(unread).getByText("2 unread")).toHaveAttribute("data-unread", "yes");
    cleanup();
    const read = show({ to_you: { count: 3, unread: 0 } }).row;
    expect(read).toHaveAttribute("data-unread", "no");
    expect(within(read).getByText("To you")).toHaveAttribute("data-unread", "no");
    expect(read).not.toHaveTextContent("unread");
  });

  it("saves the last line when there is nothing to put on it", () => {
    const { row } = show({ participants: ["claude-host"], last_message: { sender: "claude-host" } });
    expect(row.querySelector(".thread-row-bottom")).toBeNull();
  });

  it("shortens the time and keeps the whole date in its title", () => {
    const at = new Date().toISOString();
    const time = within(show({ last_at: at }).row).getByText(formatWhenShort(at, "en"));
    expect(time).toHaveAttribute("title", formatWhen(at, "en"));
    expect(time.textContent).not.toBe(time.title);
  });

  it("hands over its button, so that focus can come back to it", async () => {
    const { row, onOpen } = show({});
    await userEvent.setup().click(row);
    expect(onOpen).toHaveBeenCalledExactlyOnceWith(row);
  });
});
