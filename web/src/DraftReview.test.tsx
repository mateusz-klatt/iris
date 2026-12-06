import { act, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useState } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { DraftBody, DraftReview } from "./DraftReview";
import { useReview } from "./review";
import i18n from "./i18n";

beforeEach(async () => {
  document.documentElement.lang = "en";
  await i18n.changeLanguage("en");
});

afterEach(() => {
  vi.unstubAllGlobals();
});

// A form like the console's: every edit gives the draft a new key, submit opens the review.
function Form({ onSend, sendable = true, sending = false }: { onSend: (body: string) => void; sendable?: boolean; sending?: boolean }) {
  const [draft, setDraft] = useState({ body: "**hi**", key: "k0" });
  const review = useReview(draft.key);
  return (
    <form
      onSubmit={(event) => {
        event.preventDefault();
        review.start();
      }}
    >
      <DraftBody value={draft.body} onChange={(body) => setDraft((current) => ({ body, key: `${current.key}+` }))} />
      <DraftReview
        review={review}
        recipients={["alice", "bob"]}
        subject="Rollout"
        body={draft.body}
        sendable={sendable}
        sending={sending}
        sendLabel="Send"
        onSend={() => onSend(draft.body)}
      />
    </form>
  );
}

describe("DraftBody", () => {
  it("previews the draft with the thread's renderer and goes back to editing", async () => {
    const user = userEvent.setup();
    render(<Form onSend={() => {}} />);
    expect(screen.getByRole("button", { name: "Edit" })).toHaveAttribute("aria-pressed", "true");
    await user.click(screen.getByRole("button", { name: "Preview" }));
    const preview = screen.getByRole("region", { name: "Preview" });
    expect(preview.querySelector("strong")).toHaveTextContent("hi");
    expect(screen.queryByRole("textbox")).toBeNull();
    await user.click(screen.getByRole("button", { name: "Edit" }));
    expect(screen.getByRole("textbox", { name: "Message" })).toHaveValue("**hi**");
  });

  it("says so when there is nothing to preview", async () => {
    const user = userEvent.setup();
    render(<DraftBody value="  " onChange={() => {}} />);
    await user.click(screen.getByRole("button", { name: "Preview" }));
    expect(screen.getByRole("region", { name: "Preview" })).toHaveTextContent("Nothing to preview yet.");
  });

  it("opens the review on Ctrl+Enter or Command+Enter, and Enter alone is a new line", async () => {
    const user = userEvent.setup();
    render(<Form onSend={() => {}} />);
    const box = screen.getByRole("textbox", { name: "Message" });
    expect(box).toHaveAccessibleDescription("Press Ctrl+Enter or Command+Enter to review.");
    await user.type(box, "{Enter}");
    expect(screen.queryByRole("heading", { name: "Check before sending" })).toBeNull();
    await user.type(box, "{Control>}{Enter}{/Control}");
    expect(screen.getByRole("heading", { name: "Check before sending" })).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Back to the draft" }));
    await user.type(box, "{Meta>}{Enter}{/Meta}");
    expect(screen.getByRole("heading", { name: "Check before sending" })).toBeInTheDocument();
  });

  it("does nothing on Ctrl+Enter outside a form", async () => {
    const user = userEvent.setup();
    render(<DraftBody value="x" onChange={() => {}} />);
    await user.type(screen.getByRole("textbox"), "{Control>}{Enter}{/Control}");
    expect(screen.getByRole("textbox")).toBeInTheDocument();
  });

  it("writes Markdown via formatting buttons, restores focus and selection, and keeps preview rules intact", async () => {
    const user = userEvent.setup();
    function Editor() {
      const [body, setBody] = useState("hello world");
      return <DraftBody value={body} onChange={setBody} />;
    }
    render(<Editor />);
    const toolbar = screen.getByRole("toolbar", { name: "Formatting" });
    const box = screen.getByRole("textbox", { name: "Message" }) as HTMLTextAreaElement;

    box.focus();
    box.setSelectionRange(6, 11);
    await user.click(within(toolbar).getByRole("button", { name: "Bold" }));
    expect(box).toHaveValue("hello **world**");
    expect(box).toHaveFocus();
    expect(box.selectionStart).toBe(8);
    expect(box.selectionEnd).toBe(13);

    await user.click(within(toolbar).getByRole("button", { name: "Heading" }));
    expect(box).toHaveValue("## hello **world**");
    expect(box).toHaveFocus();

    box.setSelectionRange(3, 8);
    await user.click(within(toolbar).getByRole("button", { name: "Italic" }));
    expect(box).toHaveValue("## *hello* **world**");

    box.setSelectionRange(0, 0);
    await user.click(within(toolbar).getByRole("button", { name: "Bulleted list" }));
    expect(box).toHaveValue("- ## *hello* **world**");

    await user.clear(box);
    await user.type(box, "cmd");
    box.setSelectionRange(0, 3);
    await user.click(within(toolbar).getByRole("button", { name: "Inline code" }));
    expect(box).toHaveValue("`cmd`");

    await user.clear(box);
    await user.type(box, "notes");
    box.setSelectionRange(0, 5);
    await user.click(within(toolbar).getByRole("button", { name: "Link" }));
    expect(box).toHaveValue("[notes]()");
    expect(box).toHaveFocus();
    expect(box.selectionStart).toBe(8);
    expect(box.selectionEnd).toBe(8);
    await user.keyboard("javascript:alert(1)");
    expect(box).toHaveValue("[notes](javascript:alert(1))");

    await user.click(screen.getByRole("button", { name: "Preview" }));
    const preview = screen.getByRole("region", { name: "Preview" });
    expect(preview.querySelector("a")).toBeNull();
    expect(preview).toHaveTextContent("notes");

    await user.click(screen.getByRole("button", { name: "Edit" }));
    const editedToolbar = screen.getByRole("toolbar", { name: "Formatting" });
    const editedBox = screen.getByRole("textbox", { name: "Message" }) as HTMLTextAreaElement;
    await user.clear(editedBox);
    await user.type(editedBox, "echo ok");
    editedBox.setSelectionRange(0, 7);
    await user.click(within(editedToolbar).getByRole("button", { name: "Code block" }));
    expect(editedBox).toHaveValue("```\necho ok\n```");
    expect(editedBox).toHaveFocus();
  });

  it("shows edit and live preview side by side at wide widths and tabs when narrowed", async () => {
    const user = userEvent.setup();
    let matches = true;
    const listeners = new Set<() => void>();
    vi.stubGlobal("matchMedia", () => ({
      get matches() {
        return matches;
      },
      addEventListener: (_event: string, listener: () => void) => listeners.add(listener),
      removeEventListener: (_event: string, listener: () => void) => listeners.delete(listener),
    }));

    render(<Form onSend={() => {}} />);
    expect(screen.queryByRole("group", { name: "Editor view" })).toBeNull();
    const box = screen.getByRole("textbox", { name: "Message" });
    const preview = screen.getByRole("region", { name: "Preview" });
    expect(box).toBeVisible();
    expect(preview.querySelector("strong")).toHaveTextContent("hi");

    await user.type(box, " *live*");
    expect(preview.querySelector("em")).toHaveTextContent("live");

    await user.type(box, "{Control>}{Enter}{/Control}");
    expect(screen.getByRole("heading", { name: "Check before sending" })).toBeInTheDocument();

    matches = false;
    act(() => {
      for (const listener of listeners) {
        listener();
      }
    });
    expect(screen.getByRole("group", { name: "Editor view" })).toBeVisible();
    expect(screen.queryByRole("region", { name: "Preview" })).toBeNull();
  });
});

describe("DraftReview", () => {
  it("shows every recipient, the subject and the rendered body before Send", async () => {
    const user = userEvent.setup();
    const onSend = vi.fn();
    render(<Form onSend={onSend} />);
    await user.click(screen.getByRole("button", { name: "Review" }));
    const review = screen.getByRole("region", { name: "Check before sending" });
    expect([...review.querySelectorAll("li")].map((item) => item.textContent)).toEqual(["alice", "bob"]);
    expect(review).toHaveTextContent("Rollout");
    expect(review).toHaveTextContent("Sessions receiving this message: 2. Where wake is enabled, each session may be woken and spend model budget.");
    expect(review.querySelector(".message-body strong")).toHaveTextContent("hi");
    const send = screen.getByRole("button", { name: "Send" });
    expect(send).toHaveFocus();
    expect(onSend).not.toHaveBeenCalled();
    await user.click(send);
    expect(onSend).toHaveBeenCalledWith("**hi**");
  });

  it("closes when the draft is edited, so what is sent was reviewed", async () => {
    const user = userEvent.setup();
    const onSend = vi.fn();
    render(<Form onSend={onSend} />);
    await user.click(screen.getByRole("button", { name: "Review" }));
    await user.type(screen.getByRole("textbox", { name: "Message" }), "!");
    expect(screen.queryByRole("button", { name: "Send" })).toBeNull();
    expect(screen.getByRole("button", { name: "Review" })).toBeEnabled();
    expect(onSend).not.toHaveBeenCalled();
  });

  it("goes back to editing without sending", async () => {
    const user = userEvent.setup();
    const onSend = vi.fn();
    render(<Form onSend={onSend} />);
    await user.click(screen.getByRole("button", { name: "Review" }));
    await user.click(screen.getByRole("button", { name: "Back to the draft" }));
    expect(screen.queryByRole("heading", { name: "Check before sending" })).toBeNull();
    expect(onSend).not.toHaveBeenCalled();
  });

  it("cannot be opened or sent while the draft is not sendable or a send is in flight", () => {
    const { rerender } = render(<Form onSend={() => {}} sendable={false} />);
    expect(screen.getByRole("button", { name: "Review" })).toBeDisabled();
    rerender(<Form onSend={() => {}} sending />);
    expect(screen.getByRole("button", { name: "Review" })).toBeDisabled();
  });

  it("disables Send while sending", async () => {
    const user = userEvent.setup();
    function Sending() {
      const [sending, setSending] = useState(false);
      const review = useReview("k");
      return (
        <form
          onSubmit={(event) => {
            event.preventDefault();
            review.start();
          }}
        >
          <DraftReview review={review} recipients={["a"]} subject="s" body="b" sendable sending={sending} sendLabel="Send" onSend={() => setSending(true)} />
        </form>
      );
    }
    render(<Sending />);
    await user.click(screen.getByRole("button", { name: "Review" }));
    await user.click(screen.getByRole("button", { name: "Send" }));
    expect(screen.getByRole("button", { name: "Send" })).toBeDisabled();
  });

  it("omits the session wake notice when sending only to human mailboxes", async () => {
    const user = userEvent.setup();
    function HumanOnly() {
      const review = useReview("k");
      return (
        <form
          onSubmit={(event) => {
            event.preventDefault();
            review.start();
          }}
        >
          <DraftReview review={review} recipients={["human", "human:rp_iris"]} subject="s" body="b" sendable sending={false} sendLabel="Send" onSend={() => {}} />
        </form>
      );
    }
    render(<HumanOnly />);
    await user.click(screen.getByRole("button", { name: "Review" }));
    const review = screen.getByRole("region", { name: "Check before sending" });
    expect(review.querySelector(".draft-review-wake")).toBeNull();
  });
});
