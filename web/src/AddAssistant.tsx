import { useEffect, useRef, useState, type FormEvent } from "react";
import { useTranslation } from "react-i18next";

import { ApiError } from "./api";
import { addOwnAssistant, getSession, type AccountSession } from "./accountApi";
import type { IssuedAssistant } from "./AssistantCredentials";
import CopyValue from "./CopyValue";
import { focusLost } from "./focusLost";
import { sessionEnded } from "./sessionEnded";
import { Isolated } from "./SharedAuthor";
import "./account.css";

/** What is known about each assistant (ADR 050). ChatGPT and Gemini show a callback URL of their own. */
const presets = {
  chatgpt: { name: "ChatGPT", redirect_uri: "", auth_method: "client_secret_basic" },
  claude: { name: "Claude", redirect_uri: "https://claude.ai/api/mcp/auth_callback", auth_method: "client_secret_post" },
  gemini: { name: "Gemini", redirect_uri: "", auth_method: "client_secret_post" },
  other: { name: "", redirect_uri: "", auth_method: "client_secret_basic" },
};
type Preset = keyof typeof presets;

const fieldTexts: Record<string, string> = {
  name: "ownAssistants.nameInvalid",
  redirect_uri: "ownAssistants.callbackInvalid",
  auth_method: "ownAssistants.methodInvalid",
};

const formTexts: Record<number, string> = {
  404: "ownAssistants.off",
  409: "ownAssistants.limit",
  429: "account.passRateLimit",
};

/** Why nothing was added, at the field to correct or, without one, for the form as a whole. */
type Refusal = { field?: string; text: string };

interface AddAssistantProps {
  session: AccountSession;
  serverURL: string;
  onIssued: (issued: IssuedAssistant) => void;
  /** Called when only the hub's list can tell whether it added the assistant. */
  onUnsure: () => void;
  onSignedOut: () => void;
}

/** The form that adds an assistant. The hub's rules decide, so the browser only asks for every field. */
export default function AddAssistant({ session, serverURL, onIssued, onUnsure, onSignedOut }: AddAssistantProps) {
  const { t } = useTranslation();
  const [preset, setPreset] = useState<Preset>("chatgpt");
  const [values, setValues] = useState(presets.chatgpt);
  const [password, setPassword] = useState("");
  const [saving, setSaving] = useState(false);
  const [refusal, setRefusal] = useState<Refusal | null>(null);
  const form = useRef<HTMLFormElement>(null);
  const submit = useRef<HTMLButtonElement>(null);
  const mounted = useRef(true);

  useEffect(() => {
    mounted.current = true;
    return () => { mounted.current = false; };
  }, []);

  // The form is disabled while the hub answers, and focus with it. A person who has moved on
  // keeps their place.
  useEffect(() => {
    if (refusal === null || (!focusLost(form.current!) && !form.current!.contains(document.activeElement))) return;
    (refusal.field === undefined ? submit.current! : document.getElementById(`iris-add-${refusal.field}`)!).focus();
  }, [refusal]);

  /** Finds the reason for a failure, or null when the browser session is over. */
  const explain = async (error: unknown): Promise<Refusal | null> => {
    if (!(error instanceof ApiError) || error.status >= 500) return { text: "ownAssistants.unsure" };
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
    // Only "Other" shows the method, so only there can a person correct it.
    const { field = "" } = error;
    const text = field === "auth_method" && preset !== "other" ? undefined : fieldTexts[field];
    return text === undefined ? { text: formTexts[error.status] ?? "ownAssistants.addFailed" } : { field, text };
  };

  const add = async (event: FormEvent) => {
    event.preventDefault();
    setSaving(true);
    setRefusal(null);
    try {
      // A copied address often brings a space along, and no callback URL can begin or end with one.
      const { client, client_secret: secret } = await addOwnAssistant({ ...values, redirect_uri: values.redirect_uri.trim(), current_password: password });
      onIssued({ serverURL, client, secret });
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
      if (reason.text === "ownAssistants.unsure") onUnsure();
    }
  };

  const refused = (field: string) => refusal?.field === field;
  const control = (field: string) => ({
    id: `iris-add-${field}`, name: field, required: true, disabled: saving,
    "aria-invalid": refused(field), "aria-describedby": `iris-add-${field}-note`,
  });
  // In a right-to-left text, https:// needs its own direction.
  const reason = refusal === null ? null : <Isolated values={{ https: "https://" }} text={(slots) => t(refusal.text, slots)} />;
  /** What a field is for, or why the hub refused what is in it. */
  const note = (field: string, hint = "") => <small id={`iris-add-${field}-note`} data-state={refused(field) ? "error" : undefined}>{refused(field) ? reason : hint}</small>;

  return <form ref={form} className="settings-form iris-add" aria-labelledby="iris-add-heading" onChange={() => setRefusal(null)} onSubmit={(event) => void add(event)}>
    <h3 id="iris-add-heading">{t("ownAssistants.addTitle")}</h3>
    <p>{t("ownAssistants.steps")}</p>
    <dl className="account-facts"><CopyValue id="iris-add-server" label={t("ownAssistants.serverURL")} value={serverURL} /></dl>
    <label htmlFor="iris-add-preset">{t("ownAssistants.preset")}</label>
    <select id="iris-add-preset" name="preset" value={preset} disabled={saving} onChange={(event) => {
      const next = event.target.value as Preset;
      setPreset(next);
      setValues(presets[next]);
    }}>{Object.entries(presets).map(([key, { name }]) => <option key={key} value={key}>{name || t("ownAssistants.other")}</option>)}</select>
    <label htmlFor="iris-add-name">{t("ownAssistants.name")}</label>
    <input {...control("name")} autoComplete="off" value={values.name} onChange={(event) => setValues({ ...values, name: event.target.value })} />
    {note("name")}
    <label htmlFor="iris-add-redirect_uri">{t("ownAssistants.callbackURL")}</label>
    <input {...control("redirect_uri")} dir="ltr" inputMode="url" autoCapitalize="none" spellCheck={false} autoComplete="off" value={values.redirect_uri} onChange={(event) => setValues({ ...values, redirect_uri: event.target.value })} />
    {note("redirect_uri", t("ownAssistants.callbackHint"))}
    {preset === "other" ? <>
      <label htmlFor="iris-add-auth_method">{t("ownAssistants.method")}</label>
      <select {...control("auth_method")} value={values.auth_method} onChange={(event) => setValues({ ...values, auth_method: event.target.value })}>
        <option>client_secret_basic</option>
        <option>client_secret_post</option>
      </select>
      {note("auth_method", t("ownAssistants.methodHint"))}
    </> : null}
    {/* Without it, a password manager takes the callback URL for the user name. */}
    <input id="iris-add-username" name="username" autoComplete="username" value={session.account.username} readOnly hidden />
    <label htmlFor="iris-add-current_password">{t("account.currentPass")}</label>
    <input {...control("current_password")} type="password" autoComplete="current-password" value={password} onChange={(event) => setPassword(event.target.value)} />
    {note("current_password", t("ownAssistants.passHint"))}
    <button ref={submit} type="submit" className="primary-button" disabled={saving}>{t(saving ? "ownAssistants.adding" : "ownAssistants.add")}</button>
    {/* This line says a refused field's reason too: a person who has left the form hears nothing of its note. */}
    <p className="form-status" data-state="error" role="status">{reason}</p>
  </form>;
}
