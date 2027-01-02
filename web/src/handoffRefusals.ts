import type { TFunction } from "i18next";

import { ApiError, type Refusal } from "./api";
import { formatWhen } from "./i18n";
import type { NoteKind } from "./notesApi";
import { noteWords, type NoteKey } from "./noteWords";

/** What a request was about, which decides what `not_found` means: one note, or all of a repository or a person. */
export type Subject = "scope" | "note";

type Words = (typeof noteWords)[NoteKind];

const sharedKeys = (words: Words) => new Map<string, NoteKey | undefined>([
  ["notes_off", words.notesOff],
  ["not_found scope", words.noScope],
  ["not_found note", words.noNote],
  ["scope_closed isolated", words.isolated],
  ["scope_closed purge", words.beingPurged],
  ["scope_closed recovery_pending", words.recovery],
  ["temporarily_unavailable", words.unavailable],
  ["stale_stream", "handoffs.unsaved.staleStream"],
]);

// These come before the shared ones.
const changeKeys = (words: Words) => new Map<string, NoteKey>([
  ["forbidden", words.forbidden],
  // The hub refuses a change for this reason before it writes anything.
  ["temporarily_unavailable", "handoffs.unsaved.unavailable"],
  ["too_large note_text_limit", "handoffs.unsaved.textLimit"],
  ["too_large note_count_limit", words.countLimit],
]);

/** What the hub said about its refusal. Empty when the failure is not the hub's. */
export function refusalOf(error: unknown): Refusal {
  return (error instanceof ApiError ? error.refusal : undefined) ?? {};
}

/** Whether the refusal of a change can mean that the person may no longer read what the page shows. */
export function mayHaveLostAccess(error: unknown): boolean {
  return ["not_found", "scope_closed", "notes_off"].includes(String(refusalOf(error).code));
}

/** The code, with the detail that makes the difference for a reader. */
function refusalName(error: unknown, subject: Subject): string {
  const { code, details } = refusalOf(error);
  switch (code) {
    case "scope_closed": return `${code} ${details?.reason}`;
    case "too_large": return `${code} ${details?.limit}`;
    case "not_found": return `${code} ${subject}`;
    default: return String(code);
  }
}

/** Why a list, a note or a preview can't be shown. */
export function refusalText(error: unknown, kind: NoteKind, subject: Subject, t: TFunction): string {
  return t(sharedKeys(noteWords[kind]).get(refusalName(error, subject)) ?? "handoffs.failed");
}

/** The text for a refusal of a change, if it has one of its own. After each of these nothing was changed. */
function changeKey(words: Words, name: string) {
  return changeKeys(words).get(name) ?? sharedKeys(words).get(name);
}

/**
 * Whether the hub may have made a change although this failure came in place of its answer. Both the
 * text for the person and what the page does next depend on it.
 */
export function mayHaveChanged(error: unknown): boolean {
  // The kind and the subject make no difference here, because `temporarily_unavailable` has a text for all of them.
  return changeKey(noteWords.handoffs, refusalName(error, "scope")) === undefined && !(error instanceof ApiError && error.status < 500);
}

/** Why a change was not made, or that this isn't known. */
export function changeText(error: unknown, kind: NoteKind, subject: Subject, t: TFunction, language: string): string {
  const name = refusalName(error, subject);
  const { details } = refusalOf(error);
  if (name === "history_expired" && details?.earliest !== undefined) {
    return t("handoffs.startEarly", { earliest: formatWhen(details.earliest, language) });
  }
  const key = changeKey(noteWords[kind], name);
  if (key !== undefined) {
    return t(key, { max: details?.max });
  }
  return t(mayHaveChanged(error) ? "handoffs.unsaved.unsure" : "handoffs.unsaved.rejected");
}
