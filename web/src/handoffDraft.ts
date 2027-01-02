import type { HandoffContent, HandoffInterval, NoteKind } from "./notesApi";

// The hub's limits. It checks all of them again.
export const maxTextBytes: Record<NoteKind, number> = { handoffs: 4096, preferences: 1024 };
const taskFormat = /^[a-z0-9._-]{1,64}$/;
const commitFormat = /^(?:[0-9a-f]{40}|[0-9a-f]{64})?$/;
const encoder = new TextEncoder();

export interface ContentDraft {
  text: string;
  commit: string;
}

export const validTask = (task: string) => taskFormat.test(task);
export const validCommit = (commit: string) => commitFormat.test(commit);
export const textBytes = (text: string) => encoder.encode(text).byteLength;

export function validContent({ text, commit }: ContentDraft, kind: NoteKind): boolean {
  return text !== "" && textBytes(text) <= maxTextBytes[kind] && validCommit(commit);
}

export function sentContent({ text, commit }: ContentDraft): HandoffContent {
  return commit === "" ? { text } : { text, source_commit: commit };
}

/** The values of two datetime-local inputs, in the browser's time zone. */
export interface IntervalDraft {
  from: string;
  until: string;
}

export interface CheckedInterval {
  /** Present when the interval can be sent. */
  sent?: HandoffInterval;
  problem?: "handoffs.startEarly" | "handoffs.endEarly" | "handoffs.future";
}

// An input accepts years that a Date can't hold. They are all in the future.
function instant(local: string): number {
  const at = Date.parse(local);
  return Number.isNaN(at) ? Infinity : at;
}

/**
 * Checks an interval in the past against the times that the hub answers for. `latest` is when the
 * note was read, so the browser's clock counts too if it is later. The hub decides.
 */
export function checkInterval({ from, until }: IntervalDraft, { earliest, latest }: { earliest: string; latest: string }): CheckedInterval {
  if (from === "") {
    return {};
  }
  const start = instant(from);
  const ends = until === "" ? [] : [instant(until)];
  if (start < Date.parse(earliest)) {
    return { problem: "handoffs.startEarly" };
  }
  if (Math.max(start, ...ends) > Math.max(Date.parse(latest), Date.now())) {
    return { problem: "handoffs.future" };
  }
  if (ends.some((end) => end <= start)) {
    return { problem: "handoffs.endEarly" };
  }
  const [valid_until] = ends.map((end) => new Date(end).toISOString());
  return { sent: { valid_from: new Date(start).toISOString(), ...(valid_until === undefined ? {} : { valid_until }) } };
}
