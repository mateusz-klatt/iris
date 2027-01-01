import type { AccountSession } from "./accountApi";
import { readByPost } from "./api";

/** Whether the hub serves handoffs (iris serve --notes). An older hub does not say. */
export function servesHandoffs(session: AccountSession & { notes?: boolean }): boolean {
  return session.notes === true;
}

/** Who wrote a version. The names are in the version's untrusted data. */
export type NoteAuthor =
  | { kind: "agent"; agent_id: string }
  | { kind: "person"; account_id: string }
  | { kind: "assistant"; account_id: string };

/** What a session or a person chose. Show it as plain text only. */
export interface NoteUntrusted {
  /** Absent for a withdrawal. A list leaves it out. */
  text?: string;
  author_name?: string;
  client?: string;
  /** The name of the assistant that a person wrote through. */
  connector?: string;
  /** The author's claim. Iris does not check it. */
  source_commit?: string;
}

export interface NoteVersion {
  sequence: number;
  valid_from: string;
  /** Absent when the version has no end. */
  valid_until?: string;
  recorded_at: string;
  author: NoteAuthor;
}

/** `no_fact`: no version applies at the time that was asked for. */
export type NoteState = "fact" | "withdrawn" | "no_fact";

export interface HandoffItem {
  note_id: string;
  head_sequence: number;
  state: NoteState;
  /** The version that applies now, which can be older than the newest. Absent with `no_fact`. */
  version?: NoteVersion;
  bytes: number;
  untrusted_data: NoteUntrusted & { task: string };
}

/** At most 16 handoffs, in the order of their tasks. */
export interface HandoffsPage {
  stream: string;
  handoffs: HandoffItem[];
  /** Present when more follow: pass it as `before`. */
  next?: string;
}

export interface Handoff {
  stream: string;
  note_id: string;
  head_sequence: number;
  /** The hub answers for times from `earliest` to `latest`. */
  earliest: string;
  latest: string;
  state: NoteState;
  version?: NoteVersion;
  untrusted_data: NoteUntrusted & { task: string };
}

export interface HandoffHistoryVersion extends NoteVersion {
  state: "fact" | "withdrawn";
  untrusted_data: NoteUntrusted;
}

/** At most 20 of the versions that the hub still keeps, newest first. */
export interface HandoffHistoryPage {
  stream: string;
  note_id: string;
  head_sequence: number;
  earliest: string;
  latest: string;
  versions: HandoffHistoryVersion[];
  /** Present when older versions follow: pass it as `before`. */
  next?: string;
}

// These reads are POSTs, because a proxy logs addresses.
export function listHandoffs(query: { repository_id: string; before?: string }, signal: AbortSignal): Promise<HandoffsPage> {
  return readByPost("/v1/ui/handoffs/list", query, signal);
}

export function readHandoff(query: { repository_id: string; note_id: string }, signal: AbortSignal): Promise<Handoff> {
  return readByPost("/v1/ui/handoffs/read", query, signal);
}

export function readHandoffHistory(query: { repository_id: string; note_id: string; before?: string }, signal: AbortSignal): Promise<HandoffHistoryPage> {
  return readByPost("/v1/ui/handoffs/history", query, signal);
}
