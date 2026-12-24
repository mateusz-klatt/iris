import { useState } from "react";
import { useTranslation } from "react-i18next";

import { addOwnHost, type AccountSession, type IssuedHostCode } from "./accountApi";
import HubForm from "./HubForm";

interface AddComputerProps {
  session: AccountSession;
  onIssued: (issued: IssuedHostCode) => void;
  /** Called when only the hub's list can tell whether it made a code. */
  onUnsure: () => void;
  onSignedOut: () => void;
}

/** The form that makes a code for one computer. */
export default function AddComputer({ session, onIssued, onUnsure, onSignedOut }: AddComputerProps) {
  const { t } = useTranslation();
  const [label, setLabel] = useState("");

  return <HubForm session={session} prefix="iris-computer" texts="ownHosts" fieldTexts={{ label: "ownAssistants.nameInvalid" }}
    // The keyboard of a phone leaves a space after a word, and no name can end with one.
    send={(password) => addOwnHost({ label: label.trim(), current_password: password })}
    onSent={onIssued} onUnsure={onUnsure} onSignedOut={onSignedOut}
    fields={({ control, note }) => <>
      <label htmlFor="iris-computer-label">{t("ownHosts.name")}</label>
      <input {...control("label")} autoComplete="off" value={label} onChange={(event) => setLabel(event.target.value)} />
      {note("label", t("ownHosts.nameHint"))}
    </>} />;
}
