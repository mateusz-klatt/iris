import type { AccountSession } from "./accountApi";
import { readByPost } from "./api";

/** Whether the hub serves handoffs (iris serve --notes). An older hub does not say. */
export function servesHandoffs(session: AccountSession): boolean {
  return session.notes === true;
}

/**
 * Whether this account has the page of handoffs. Where they are turned off, an operator can still
 * delete those that the hub has stored.
 */
export function hasHandoffsPage(session: AccountSession): boolean {
  return servesHandoffs(session) || (session.notes === false && session.account.role === "operator");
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
  /** The size of the text. Present only with `fact`. */
  bytes?: number;
  untrusted_data: NoteUntrusted & { task: string };
}

/** What agents and assistants may do with the handoffs of a repository. */
export type HandoffSharing = "update" | "read" | "off";

/** At most 16 handoffs, in the order of their tasks. */
export interface HandoffsPage {
  stream: string;
  /** Whether this account may create and update. */
  can_record: boolean;
  /** Needed to create. Present when the account can record. */
  creation_generation?: string;
  /** Whether this account may do what only an operator does. */
  can_manage: boolean;
  sharing: HandoffSharing;
  /** Iris turned sharing off, for example after a merge, and no operator has chosen again. */
  sharing_review: boolean;
  handoffs: HandoffItem[];
  /** Present when more follow: pass it as `before`. */
  next?: string;
}

export interface Handoff {
  stream: string;
  can_record: boolean;
  note_id: string;
  head_sequence: number;
  /** The hub answers for times from `earliest` to `latest`. */
  earliest: string;
  latest: string;
  /** The two times that this answer is for. */
  valid_at: string;
  recorded_at: string;
  state: NoteState;
  version?: NoteVersion;
  untrusted_data: NoteUntrusted & { task: string };
}

/** The newest version of a handoff. Its number grows within a stream; a restored hub has another stream. */
export type HandoffHeadVersion = Pick<Handoff, "stream" | "head_sequence">;

export const sameHead = (one: HandoffHeadVersion, other: HandoffHeadVersion) => one.stream === other.stream && one.head_sequence === other.head_sequence;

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

/** The handoff that a change is for, as the person has seen it. */
export interface HandoffHead {
  repository_id: string;
  stream: string;
  note_id: string;
  expected_head: number;
}

/** What a version says. The hub refuses an empty text. */
export interface HandoffContent {
  text: string;
  /** 40 or 64 hexadecimal digits in small letters. */
  source_commit?: string;
}

export type NewHandoff = HandoffContent & { repository_id: string; stream: string; task: string; creation_generation?: string };

/** An interval in the past, in UTC. Without `valid_until` it has no end. */
export interface HandoffInterval {
  valid_from: string;
  valid_until?: string;
}

/** The answer to a new version. */
export interface RecordedHandoff {
  stream: string;
  note_id: string;
  head_sequence: number;
  recorded_at: string;
  /** Present after a create. */
  creation_generation?: string;
}

export interface HandoffDeletion {
  stream: string;
  creation_generation: string;
  note_id: string;
  head_sequence: number;
}

export interface HandoffsPurge {
  stream: string;
  creation_generation: string;
  /** How many handoffs there are, not how many versions. */
  count: number;
}

// All of these are POSTs, because a proxy logs addresses.
export function listHandoffs(query: { repository_id: string; before?: string }, signal?: AbortSignal): Promise<HandoffsPage> {
  return readByPost("/v1/ui/handoffs/list", query, signal);
}

export function readHandoff(query: { repository_id: string } & ({ note_id: string } | { task: string }), signal?: AbortSignal): Promise<Handoff> {
  return readByPost("/v1/ui/handoffs/read", query, signal);
}

export function readHandoffHistory(query: { repository_id: string; note_id: string; before?: string }, signal: AbortSignal): Promise<HandoffHistoryPage> {
  return readByPost("/v1/ui/handoffs/history", query, signal);
}

export function recordHandoff(change: NewHandoff | (HandoffHead & HandoffContent)): Promise<RecordedHandoff> {
  return readByPost("/v1/ui/handoffs/record", change);
}

export function correctHandoff(change: HandoffHead & HandoffContent & HandoffInterval): Promise<RecordedHandoff> {
  return readByPost("/v1/ui/handoffs/correct", change);
}

/** Without an interval the handoff is withdrawn from now on. */
export function withdrawHandoff(change: HandoffHead & Partial<HandoffInterval>): Promise<RecordedHandoff> {
  return readByPost("/v1/ui/handoffs/withdraw", change);
}

export function previewHandoffDeletion(query: { repository_id: string; note_id: string }): Promise<HandoffDeletion> {
  return readByPost("/v1/ui/handoffs/delete/preview", query);
}

export function deleteHandoff(change: HandoffHead): Promise<unknown> {
  return readByPost("/v1/ui/handoffs/delete", change);
}

export function shareHandoffs(change: { repository_id: string; stream: string; sharing: HandoffSharing }): Promise<unknown> {
  return readByPost("/v1/ui/handoffs/sharing", change);
}

export function previewHandoffsPurge(query: { repository_id: string }): Promise<HandoffsPurge> {
  return readByPost("/v1/ui/handoffs/purge/preview", query);
}

export function purgeHandoffs(change: { repository_id: string; stream: string; creation_generation: string }): Promise<unknown> {
  return readByPost("/v1/ui/handoffs/purge", change);
}
