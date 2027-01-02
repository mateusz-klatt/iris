import type { TranslationResource } from "./i18n";
import type { NoteKind } from "./notesApi";

type KeyOf<Texts, Path extends string> = {
  [Name in keyof Texts & string]: Texts[Name] extends string ? `${Path}.${Name}` : KeyOf<Texts[Name], `${Path}.${Name}`>;
}[keyof Texts & string];

/** A text in one of the two blocks of the catalog for notes. */
export type NoteKey = KeyOf<TranslationResource["handoffs"], "handoffs"> | KeyOf<TranslationResource["preferences"], "preferences">;

/**
 * The texts that depend on the kind of notes. Every other text of these pages fits both kinds, and
 * the pages take it from "handoffs" as it is.
 */
export const noteWords = {
  handoffs: {
    title: "handoffs.title",
    list: "handoffs.list",
    loading: "handoffs.loading",
    loaded: "handoffs.loaded",
    grown: "handoffs.grown",
    empty: "handoffs.empty",
    one: "handoffs.one",
    opening: "handoffs.opening",
    opened: "handoffs.opened",
    noVersions: "handoffs.noVersions",
    create: "handoffs.create",
    warning: "handoffs.warning",
    name: "handoffs.task",
    checkedName: "handoffs.checkedTask",
    exists: "handoffs.exists",
    newerDraft: "handoffs.newerDraft",
    newer: "handoffs.newer",
    stillFree: "handoffs.stillFree",
    withdrawHint: "handoffs.withdrawHint",
    deleteQuestion: "handoffs.deleteQuestion",
    purgeQuestion: "handoffs.purgeQuestion",
    purgeChanged: "handoffs.purgeChanged",
    purging: "handoffs.purging",
    notesOff: "handoffs.refused.notesOff",
    noScope: "handoffs.refused.noRepository",
    noNote: "handoffs.refused.noHandoff",
    isolated: "handoffs.refused.isolated",
    beingPurged: "handoffs.refused.purge",
    recovery: "handoffs.refused.recovery",
    unavailable: "handoffs.refused.unavailable",
    forbidden: "handoffs.unsaved.forbidden",
    countLimit: "handoffs.unsaved.countLimit",
    listChanged: "handoffs.unsaved.listChanged",
  },
  preferences: {
    title: "preferences.title",
    list: "preferences.list",
    loading: "preferences.loading",
    loaded: "preferences.loaded",
    grown: "preferences.grown",
    empty: "preferences.empty",
    one: "preferences.one",
    opening: "preferences.opening",
    opened: "preferences.opened",
    noVersions: "preferences.noVersions",
    create: "preferences.create",
    warning: "preferences.warning",
    name: "preferences.name",
    checkedName: "preferences.checkedName",
    exists: "preferences.exists",
    newerDraft: "preferences.newerDraft",
    newer: "preferences.newer",
    stillFree: "preferences.stillFree",
    withdrawHint: "preferences.withdrawHint",
    deleteQuestion: "preferences.deleteQuestion",
    purgeQuestion: "preferences.purgeQuestion",
    purgeChanged: "preferences.purgeChanged",
    purging: "preferences.purging",
    notesOff: "preferences.refused.notesOff",
    // The person is signed in, so there is no account that they could miss or may not read.
    noScope: undefined,
    noNote: "preferences.refused.noNote",
    isolated: "preferences.refused.isolated",
    beingPurged: "preferences.refused.purge",
    recovery: "preferences.refused.recovery",
    unavailable: "preferences.refused.unavailable",
    // Nobody gives a person rights to their own notes, so this can't be about rights.
    forbidden: "handoffs.unsaved.rejected",
    countLimit: "preferences.unsaved.countLimit",
    listChanged: "preferences.unsaved.listChanged",
  },
} as const satisfies Record<NoteKind, Record<string, NoteKey | undefined>>;
