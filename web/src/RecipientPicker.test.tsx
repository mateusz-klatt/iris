import { useState } from "react";
import { fireEvent, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { describe, expect, it, vi } from "vitest";
import { RecipientPicker } from "./RecipientPicker";
import { sessionOverview } from "./test/server";
import "./i18n";

describe("recipient selection", () => {
  it("searches names and hosts without losing a selection hidden by search", async () => {
    function Form() {
      const [selected, setSelected] = useState<string[]>([]);
      return <RecipientPicker agents={sessionOverview.agents} selected={selected} onChange={setSelected} />;
    }
    const user = userEvent.setup();
    render(<Form />);
    await user.click(screen.getByRole("checkbox", { name: /claude-host/ }));
    const search = screen.getByRole("searchbox", { name: "Find recipients" });
    await user.type(search, " HUMAN ");
    expect(screen.queryByRole("checkbox", { name: /claude-host/ })).toBeNull();
    await user.click(screen.getByRole("checkbox", { name: /^human/ }));
    await user.clear(search);
    expect(screen.getByRole("checkbox", { name: /claude-host/ })).toBeChecked();
    await user.click(screen.getByRole("checkbox", { name: /claude-host/ }));
    expect(screen.getByRole("checkbox", { name: /claude-host/ })).not.toBeChecked();
    await user.click(screen.getByRole("button", { name: "Clear selection" }));
    expect(screen.getByRole("checkbox", { name: /^human/ })).not.toBeChecked();
    await user.type(search, "missing");
    expect(screen.getByText("No active agents match this search.")).toBeVisible();
    await user.clear(search);
    await user.type(search, "local");
    expect(screen.getByRole("checkbox", { name: /claude-host/ })).toBeVisible();
  });

  it("shows a console label beside the hub name and still searches by name, client and host", async () => {
    const labeled = { ...sessionOverview.agents[0]!, label: "Zebra" };
    function Form() {
      const [selected, setSelected] = useState<string[]>([]);
      return <RecipientPicker agents={[labeled]} selected={selected} onChange={setSelected} />;
    }
    const user = userEvent.setup();
    render(<Form />);
    expect(screen.getByRole("checkbox", { name: /claude-host agent label: Zebra/ })).toBeVisible();
    expect(screen.getByText("Zebra")).toHaveClass("agent-label");
    const search = screen.getByRole("searchbox", { name: "Find recipients" });
    await user.type(search, "Zebra");
    expect(screen.queryByRole("checkbox", { name: /claude-host/ })).toBeNull();
    expect(screen.getByText("No active agents match this search.")).toBeVisible();
    await user.clear(search);
    await user.type(search, "claude-host");
    expect(screen.getByRole("checkbox", { name: /claude-host agent label: Zebra/ })).toBeVisible();
  });

  it("lists inactive agents only on request, and keeps a chosen one listed", async () => {
    const ended = { ...sessionOverview.agents[0]!, id: "ag_ended", name: "codex-old-worktree", state: "ended" };
    const lost = { ...sessionOverview.agents[0]!, id: "ag_lost", name: "kimi-lost", state: "lost" };
    function Form({ initial }: { initial: string[] }) {
      const [selected, setSelected] = useState<string[]>(initial);
      return <RecipientPicker agents={[...sessionOverview.agents, ended, lost]} selected={selected} onChange={setSelected} />;
    }
    const user = userEvent.setup();
    const { unmount } = render(<Form initial={[]} />);
    expect(screen.getByRole("checkbox", { name: /claude-host/ })).toBeVisible();
    expect(screen.queryByRole("checkbox", { name: /codex-old-worktree/ })).toBeNull();
    expect(screen.queryByRole("checkbox", { name: /kimi-lost/ })).toBeNull();
    await user.click(screen.getByRole("checkbox", { name: "Include inactive agents" }));
    await user.click(screen.getByRole("checkbox", { name: /codex-old-worktree/ }));
    expect(screen.getByRole("checkbox", { name: /kimi-lost/ })).toBeVisible();
    await user.click(screen.getByRole("checkbox", { name: "Include inactive agents" }));
    expect(screen.getByRole("checkbox", { name: /codex-old-worktree/ })).toBeChecked();
    expect(screen.queryByRole("checkbox", { name: /kimi-lost/ })).toBeNull();
    unmount();
    render(<Form initial={["ag_lost"]} />);
    expect(screen.getByRole("checkbox", { name: /kimi-lost/ })).toBeChecked();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("does not silently select an agent recreated under the same name", () => {
    const changed = vi.fn();
    const { rerender } = render(<RecipientPicker agents={sessionOverview.agents} selected={["ag_claude"]} onChange={changed} />);
    rerender(<RecipientPicker agents={[{ ...sessionOverview.agents[0]!, id: "ag_recreated" }]} selected={["ag_claude"]} onChange={changed} />);
    expect(screen.getByRole("alert")).toHaveTextContent("Confirm the recipient selection");
    expect(screen.getByRole("checkbox", { name: /claude-host/ })).not.toBeChecked();
    fireEvent.click(screen.getByRole("button", { name: "Clear selection" }));
    expect(changed).toHaveBeenLastCalledWith([]);
    fireEvent.click(screen.getByRole("checkbox", { name: /claude-host/ }));
    expect(changed).toHaveBeenLastCalledWith(["ag_claude", "ag_recreated"]);
  });

  it("selects all shown non-human agents without touching hidden selections or adding human", async () => {
    const inactive = { ...sessionOverview.agents[0]!, id: "ag_old", name: "codex-old", client: "codex", state: "ended" };
    const second = { ...sessionOverview.agents[0]!, id: "ag_second", name: "codex-active", client: "codex", state: "active" };
    function Form() {
      const [selected, setSelected] = useState<string[]>(["human", "ag_claude"]);
      return <RecipientPicker agents={[...sessionOverview.agents, second, inactive]} selected={selected} onChange={setSelected} />;
    }
    const user = userEvent.setup();
    render(<Form />);

    const selectAll = screen.getByRole("button", { name: "Select all shown" });
    expect(selectAll).toBeEnabled();
    const search = screen.getByRole("searchbox", { name: "Find recipients" });
    await user.type(search, "codex");
    expect(screen.queryByRole("checkbox", { name: /claude-host/ })).toBeNull();
    expect(screen.queryByRole("checkbox", { name: /^human/ })).toBeNull();

    await user.click(selectAll);
    expect(screen.getByRole("checkbox", { name: /codex-active/ })).toBeChecked();
    expect(selectAll).toBeDisabled();

    // Turning on inactive reveals codex-old and re-enables Select all shown.
    await user.click(screen.getByRole("checkbox", { name: "Include inactive agents" }));
    expect(selectAll).toBeEnabled();
    await user.click(selectAll);
    expect(screen.getByRole("checkbox", { name: /codex-old/ })).toBeChecked();
    expect(selectAll).toBeDisabled();

    // Clearing search confirms hidden selections ("human", "ag_claude") stayed intact.
    await user.clear(search);
    expect(screen.getByRole("checkbox", { name: /^human/ })).toBeChecked();
    expect(screen.getByRole("checkbox", { name: /claude-host/ })).toBeChecked();

    // When only human or nothing matches, Select all shown is omitted.
    await user.type(search, "human");
    expect(screen.queryByRole("button", { name: "Select all shown" })).toBeNull();
    await user.click(screen.getByRole("button", { name: "Clear selection" }));
    await user.clear(search);
    await user.type(search, "missing");
    expect(screen.queryByRole("button", { name: "Select all shown" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Clear selection" })).toBeNull();
  });

  it("groups agents by repository, computer or client and counts the chosen ones in each", async () => {
    const first = sessionOverview.agents[0]!;
    const agents = [
      { ...first, id: "ag_1", name: "claude-one", host: "tower", repository_id: "rp_2" },
      { ...first, id: "ag_2", name: "codex-two", client: "codex", host: "tower", repository_id: "rp_1" },
      { ...first, id: "ag_3", name: "claude-three", host: "laptop", repository_id: "rp_2" },
      { ...first, id: "ag_4", name: "claude-four", host: "laptop", repository_id: "rp_unlisted" },
    ];
    function Form() {
      const [selected, setSelected] = useState<string[]>([]);
      return <RecipientPicker agents={agents} projects={{ rp_1: "app · rp_1", rp_2: "app · rp_2" }} selected={selected} onChange={setSelected} />;
    }
    const user = userEvent.setup();
    render(<Form />);
    // The whole list is a group too: the fieldset.
    const groups = () => screen.getAllByRole("group").slice(1).map((group) => group.querySelector("p")!.textContent);
    expect(groups()).toEqual(["app · rp_1 0 / 1", "app · rp_2 0 / 2", "rp_unlisted 0 / 1"]);
    await user.click(within(screen.getByRole("group", { name: /^app · rp_2/ })).getByRole("checkbox", { name: "claude-threeag_3" }));
    expect(groups()).toEqual(["app · rp_1 0 / 1", "app · rp_2 1 / 2", "rp_unlisted 0 / 1"]);

    // Outside its repository's group, an agent says which repository it works in.
    const grouping = screen.getByRole("combobox", { name: "Group by" });
    await user.selectOptions(grouping, "Computer");
    expect(groups()).toEqual(["laptop 1 / 2", "tower 0 / 2"]);
    expect(screen.getByRole("checkbox", { name: "claude-threeapp · rp_2 · ag_3" })).toBeChecked();
    expect(screen.getByRole("checkbox", { name: "claude-fourag_4" })).not.toBeChecked();
    await user.selectOptions(grouping, "Client");
    expect(groups()).toEqual(["claude 1 / 3", "codex 0 / 1"]);

    // The count is the group's, not only the search's.
    await user.type(screen.getByRole("searchbox", { name: "Find recipients" }), "claude-one");
    expect(groups()).toEqual(["claude 1 / 3"]);
  });
});
