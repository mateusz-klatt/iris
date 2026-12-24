import { useEffect, useRef, useState, type FormEvent, type ReactNode } from "react";
import { useTranslation } from "react-i18next";

import { ApiError } from "./api";
import { getSession, type AccountSession } from "./accountApi";
import { focusLost } from "./focusLost";
import { sessionEnded } from "./sessionEnded";
import { Isolated } from "./SharedAuthor";
import "./account.css";

/** Why the hub added nothing, at the field to correct or, without one, for the form as a whole. */
type Refusal = { field?: string; text: string };

/** What a form's own fields are made with. */
export interface HubFields {
  saving: boolean;
  /** The attributes of the control for a field, by the hub's name of it. */
  control: (field: string) => { id: string; name: string; required: boolean; disabled: boolean; "aria-invalid": boolean; "aria-describedby": string };
  /** What a field is for, or why the hub refused what is in it. */
  note: (field: string, hint?: string) => ReactNode;
}

interface HubFormProps<T> {
  session: AccountSession;
  /** The start of the ID of each element in the form. */
  prefix: string;
  /** The section of the catalog with the form's texts. */
  texts: string;
  /** What to say about each field that the person can correct when the hub refuses it. */
  fieldTexts: Record<string, string>;
  fields: (fields: HubFields) => ReactNode;
  send: (currentPassword: string) => Promise<T>;
  onSent: (answer: T) => void;
  /** Called when only the hub's list can tell whether it added anything. */
  onUnsure: () => void;
  onSignedOut: () => void;
}

/**
 * A form of the Account page that adds something with access of its own, and so asks for the current
 * password. The hub's rules decide, so the browser only asks for every field.
 */
export default function HubForm<T>({ session, prefix, texts, fieldTexts, fields, send, onSent, onUnsure, onSignedOut }: HubFormProps<T>) {
  const { t } = useTranslation();
  const [password, setPassword] = useState("");
  const [saving, setSaving] = useState(false);
  const [refusal, setRefusal] = useState<Refusal | null>(null);
  const form = useRef<HTMLFormElement>(null);
  const submit = useRef<HTMLButtonElement>(null);
  const mounted = useRef(true);
  const unsure = `${texts}.unsure`;

  useEffect(() => {
    mounted.current = true;
    return () => { mounted.current = false; };
  }, []);

  // The form is disabled while the hub answers, and focus with it. A person who has moved on
  // keeps their place.
  useEffect(() => {
    if (refusal === null || (!focusLost(form.current!) && !form.current!.contains(document.activeElement))) return;
    (refusal.field === undefined ? submit.current! : document.getElementById(`${prefix}-${refusal.field}`)!).focus();
  }, [prefix, refusal]);

  /** Finds the reason for a failure, or null when the browser session is over. */
  const explain = async (error: unknown): Promise<Refusal | null> => {
    if (!(error instanceof ApiError) || error.status >= 500) return { text: unsure };
    if (error.status === 401) {
      // The hub also answers 401 to a wrong password, which ends no session.
      try {
        await getSession(undefined, session);
        return { field: "current_password", text: "ownAssistants.passWrong" };
      } catch {
        return null;
      }
    }
    if (error.status === 403 && await sessionEnded(session)) return null;
    const { field = "" } = error;
    if (field in fieldTexts) return { field, text: fieldTexts[field]! };
    const formTexts: Record<number, string> = { 404: `${texts}.off`, 409: `${texts}.limit`, 429: "account.passRateLimit" };
    return { text: formTexts[error.status] ?? `${texts}.addFailed` };
  };

  const add = async (event: FormEvent) => {
    event.preventDefault();
    setSaving(true);
    setRefusal(null);
    try {
      onSent(await send(password));
    } catch (error) {
      if (!mounted.current) return;
      const reason = await explain(error);
      if (!mounted.current) return;
      if (reason === null) {
        onSignedOut();
        return;
      }
      setSaving(false);
      setRefusal(reason);
      if (reason.field === "current_password") setPassword("");
      if (reason.text === unsure) onUnsure();
    }
  };

  const refused = (field: string) => refusal?.field === field;
  // In a right-to-left text, https:// needs its own direction.
  const reason = refusal === null ? null : <Isolated values={{ https: "https://" }} text={(slots) => t(refusal.text, slots)} />;
  const control: HubFields["control"] = (field) => ({
    id: `${prefix}-${field}`, name: field, required: true, disabled: saving,
    "aria-invalid": refused(field), "aria-describedby": `${prefix}-${field}-note`,
  });
  const note: HubFields["note"] = (field, hint = "") => <small id={`${prefix}-${field}-note`} data-state={refused(field) ? "error" : undefined}>{refused(field) ? reason : hint}</small>;

  return <form ref={form} className="settings-form iris-add" aria-labelledby={`${prefix}-heading`} onChange={() => setRefusal(null)} onSubmit={(event) => void add(event)}>
    <h3 id={`${prefix}-heading`}>{t(`${texts}.addTitle`)}</h3>
    <p>{t(`${texts}.steps`)}</p>
    {fields({ saving, control, note })}
    {/* Without it, a password manager takes the field above the password for the user name. */}
    <input id={`${prefix}-username`} name="username" autoComplete="username" value={session.account.username} readOnly hidden />
    <label htmlFor={`${prefix}-current_password`}>{t("account.currentPass")}</label>
    <input {...control("current_password")} type="password" autoComplete="current-password" value={password} onChange={(event) => setPassword(event.target.value)} />
    {note("current_password", t(`${texts}.passHint`))}
    <button ref={submit} type="submit" className="primary-button" disabled={saving}>{t(saving ? `${texts}.adding` : `${texts}.add`)}</button>
    {/* This line says a refused field's reason too: a person who has left the form hears nothing of its note. */}
    <p className="form-status" data-state="error" role="status">{reason}</p>
  </form>;
}
