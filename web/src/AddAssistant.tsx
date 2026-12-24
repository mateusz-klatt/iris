import { useState } from "react";
import { useTranslation } from "react-i18next";

import { addOwnAssistant, type AccountSession } from "./accountApi";
import type { IssuedAssistant } from "./AssistantCredentials";
import CopyValue from "./CopyValue";
import HubForm from "./HubForm";

/** What is known about each assistant (ADR 050). ChatGPT and Gemini show a callback URL of their own. */
const presets = {
  chatgpt: { name: "ChatGPT", redirect_uri: "", auth_method: "client_secret_basic" },
  claude: { name: "Claude", redirect_uri: "https://claude.ai/api/mcp/auth_callback", auth_method: "client_secret_post" },
  gemini: { name: "Gemini", redirect_uri: "", auth_method: "client_secret_post" },
  other: { name: "", redirect_uri: "", auth_method: "client_secret_basic" },
};
type Preset = keyof typeof presets;

const fieldTexts = { name: "ownAssistants.nameInvalid", redirect_uri: "ownAssistants.callbackInvalid" };
// Only "Other" shows the method, so only there can a person correct it.
const otherTexts = { ...fieldTexts, auth_method: "ownAssistants.methodInvalid" };

interface AddAssistantProps {
  session: AccountSession;
  serverURL: string;
  onIssued: (issued: IssuedAssistant) => void;
  /** Called when only the hub's list can tell whether it added the assistant. */
  onUnsure: () => void;
  onSignedOut: () => void;
}

/** The form that adds an assistant. */
export default function AddAssistant({ session, serverURL, onIssued, onUnsure, onSignedOut }: AddAssistantProps) {
  const { t } = useTranslation();
  const [preset, setPreset] = useState<Preset>("chatgpt");
  const [values, setValues] = useState(presets.chatgpt);

  return <HubForm session={session} prefix="iris-add" texts="ownAssistants" fieldTexts={preset === "other" ? otherTexts : fieldTexts}
    // A copied address often brings a space along, and no callback URL can begin or end with one.
    send={(password) => addOwnAssistant({ ...values, redirect_uri: values.redirect_uri.trim(), current_password: password })}
    onSent={({ client, client_secret: secret }) => onIssued({ serverURL, client, secret })} onUnsure={onUnsure} onSignedOut={onSignedOut}
    fields={({ saving, control, note }) => <>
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
    </>} />;
}
