/**
 * An agent's self-chosen console label, or undefined when none may be shown.
 * The shared human mailbox has no agent label, and labels are untrusted plain text.
 */
export function visibleAgentLabel(name: string, label?: string): string | undefined {
  if (name === "human" || !label) {
    return undefined;
  }
  return label;
}
