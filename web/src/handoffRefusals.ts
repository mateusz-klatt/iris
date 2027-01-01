import type { TFunction } from "i18next";

import { ApiError, type Refusal } from "./api";
import { formatWhen } from "./i18n";

/** What a request was about, which decides what `not_found` means. */
export type Subject = "repository" | "handoff";

const sharedKeys = new Map([
  ["notes_off", "handoffs.refused.notesOff"],
  ["not_found repository", "handoffs.refused.noRepository"],
  ["not_found handoff", "handoffs.refused.noHandoff"],
  ["scope_closed isolated", "handoffs.refused.isolated"],
  ["scope_closed purge", "handoffs.refused.purge"],
  ["scope_closed recovery_pending", "handoffs.refused.recovery"],
  ["temporarily_unavailable", "handoffs.refused.unavailable"],
  ["stale_stream", "handoffs.unsaved.staleStream"],
] as const);

// These come before the shared ones.
const changeKeys = new Map([
  ["forbidden", "handoffs.unsaved.forbidden"],
  // The hub refuses a change for this reason before it writes anything.
  ["temporarily_unavailable", "handoffs.unsaved.unavailable"],
  ["too_large note_text_limit", "handoffs.unsaved.textLimit"],
  ["too_large note_count_limit", "handoffs.unsaved.countLimit"],
] as const);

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

/** Why a list, a handoff or a preview can't be shown. */
export function refusalText(error: unknown, subject: Subject, t: TFunction): string {
  return t(sharedKeys.get(refusalName(error, subject) as never) ?? "handoffs.failed");
}

/** The text for a refusal of a change, if it has one of its own. After each of these nothing was changed. */
function changeKey(name: string) {
  return changeKeys.get(name as never) ?? sharedKeys.get(name as never);
}

/**
 * Whether the hub may have made a change although this failure came in place of its answer. Both the
 * text for the person and what the page does next depend on it.
 */
export function mayHaveChanged(error: unknown): boolean {
  // The subject makes no difference here, because `not_found` has a text for both.
  return changeKey(refusalName(error, "repository")) === undefined && !(error instanceof ApiError && error.status < 500);
}

/** Why a change was not made, or that this isn't known. */
export function changeText(error: unknown, subject: Subject, t: TFunction, language: string): string {
  const name = refusalName(error, subject);
  const { details } = refusalOf(error);
  if (name === "history_expired" && details?.earliest !== undefined) {
    return t("handoffs.startEarly", { earliest: formatWhen(details.earliest, language) });
  }
  const key = changeKey(name);
  if (key !== undefined) {
    return t(key, { max: details?.max });
  }
  return t(mayHaveChanged(error) ? "handoffs.unsaved.unsure" : "handoffs.unsaved.rejected");
}
