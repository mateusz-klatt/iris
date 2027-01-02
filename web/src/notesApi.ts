import type { AccountSession } from "./accountApi";
import { readByPost } from "./api";

export interface RepositoryScope {
  kind: "handoffs";
  repositoryId: string;
}

/**
 * Whose notes: the handoffs of a repository, or the signed-in person's own notes (ADR 057). The kind
 * is also the hub's name for them in its routes.
 */
export type NoteScope = RepositoryScope | { kind: "preferences" };
export type NoteKind = NoteScope["kind"];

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

// Every type and function below serves both kinds of notes, also where its name says handoff. In all
// of them `task` is the name of a note, because a handoff is named after its task.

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

/** At most 16 notes, in the order of their names. */
export interface HandoffsPage {
  stream: string;
  /** Whether this account may create and update. */
  can_record: boolean;
  /** Needed to create. Present when the account can record. */
  creation_generation?: string;
  /** Whether this account may delete all. In a repository only an operator may. */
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

/** The newest version of a note. Its number grows within a stream; a restored hub has another stream. */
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

/** The note that a change is for, as the person has seen it. */
export interface HandoffHead {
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

export type NewHandoff = HandoffContent & { stream: string; task: string; creation_generation?: string };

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
  /** How many notes there are, not how many versions. */
  count: number;
}

/**
 * Asks for one operation on the notes of a scope. For a person's own notes the hub takes the account
 * from the session, and it says `name` where it says `task` in a handoff. All of these are POSTs,
 * because a proxy logs addresses.
 */
function ask<Answer>(scope: NoteScope, operation: string, request: object & { task?: string }, signal?: AbortSignal): Promise<Answer> {
  const { task, ...fields } = request;
  return readByPost(`/v1/ui/${scope.kind}/${operation}`, scope.kind === "handoffs"
    ? { repository_id: scope.repositoryId, task, ...fields }
    : { name: task, ...fields }, signal);
}

/** A person's own note, as the hub answers it. */
type Own<Note> = Omit<Note, "untrusted_data"> & { untrusted_data: NoteUntrusted & { name: string } };

/** Gives a person's own note the shape of a handoff, which is the only one that the pages know. */
function asHandoff<Note extends Own<object>>({ untrusted_data: { name, ...untrusted }, ...note }: Note) {
  return { ...note, untrusted_data: { ...untrusted, task: name } };
}

export async function listHandoffs(scope: NoteScope, query: { before?: string } = {}, signal?: AbortSignal): Promise<HandoffsPage> {
  if (scope.kind === "handoffs") {
    return ask(scope, "list", query, signal);
  }
  const { preferences, ...page } = await ask<Omit<HandoffsPage, "handoffs"> & { preferences: Own<HandoffItem>[] }>(scope, "list", query, signal);
  // The hub has no words for these: a person's own notes are theirs alone.
  return { ...page, can_manage: true, sharing: "off", sharing_review: false, handoffs: preferences.map(asHandoff) };
}

export async function readHandoff(scope: NoteScope, query: { note_id: string } | { task: string }, signal?: AbortSignal): Promise<Handoff> {
  return scope.kind === "handoffs" ? ask(scope, "read", query, signal) : asHandoff(await ask<Own<Handoff>>(scope, "read", query, signal));
}

export function readHandoffHistory(scope: NoteScope, query: { note_id: string; before?: string }, signal: AbortSignal): Promise<HandoffHistoryPage> {
  return ask(scope, "history", query, signal);
}

export function recordHandoff(scope: NoteScope, change: NewHandoff | (HandoffHead & HandoffContent)): Promise<RecordedHandoff> {
  return ask(scope, "record", change);
}

export function correctHandoff(scope: NoteScope, change: HandoffHead & HandoffContent & HandoffInterval): Promise<RecordedHandoff> {
  return ask(scope, "correct", change);
}

/** Without an interval the note is withdrawn from now on. */
export function withdrawHandoff(scope: NoteScope, change: HandoffHead & Partial<HandoffInterval>): Promise<RecordedHandoff> {
  return ask(scope, "withdraw", change);
}

export function previewHandoffDeletion(scope: NoteScope, query: { note_id: string }): Promise<HandoffDeletion> {
  return ask(scope, "delete/preview", query);
}

export function deleteHandoff(scope: NoteScope, change: HandoffHead): Promise<unknown> {
  return ask(scope, "delete", change);
}

/** Nobody can share their own notes. */
export function shareHandoffs(scope: RepositoryScope, change: { stream: string; sharing: HandoffSharing }): Promise<unknown> {
  return ask(scope, "sharing", change);
}

/** The hub answers this also in some states in which it shows no list, and where notes are turned off. */
export function previewHandoffsPurge(scope: NoteScope): Promise<HandoffsPurge> {
  return ask(scope, "purge/preview", {});
}

export function purgeHandoffs(scope: NoteScope, change: { stream: string; creation_generation: string }): Promise<unknown> {
  return ask(scope, "purge", change);
}
