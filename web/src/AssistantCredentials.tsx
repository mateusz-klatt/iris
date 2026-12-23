import { useEffect, useRef } from "react";
import { useTranslation } from "react-i18next";

import type { OwnAssistant } from "./accountApi";
import CopyValue from "./CopyValue";
import { Isolated } from "./SharedAuthor";
import "./account.css";

/** An assistant the hub has just added, with the secret that it does not show again. */
export interface IssuedAssistant {
  serverURL: string;
  client: OwnAssistant;
  secret: string;
}

/** What the person enters in the assistant to connect it (ADR 050). */
export default function AssistantCredentials({ serverURL, client, secret, onDone }: IssuedAssistant & { onDone: () => void }) {
  const { t } = useTranslation();
  const panel = useRef<HTMLDivElement>(null);

  useEffect(() => { panel.current!.focus(); }, []);

  return <div ref={panel} className="iris-credentials" role="group" tabIndex={-1} aria-labelledby="iris-credentials-heading" aria-describedby="iris-credentials-once">
    <h3 id="iris-credentials-heading"><Isolated values={{ client: client.name }} text={(slots) => t("ownAssistants.issuedTitle", slots)} /></h3>
    <p id="iris-credentials-once" className="readonly-notice">{t("ownAssistants.once")}</p>
    <p>{t("ownAssistants.issuedHint")}</p>
    <dl className="account-facts">
      <CopyValue id="iris-credentials-server" label={t("ownAssistants.serverURL")} value={serverURL} />
      <CopyValue id="iris-credentials-client" label={t("ownAssistants.clientID")} value={client.client_id} />
      <CopyValue id="iris-credentials-secret" label={t("ownAssistants.clientSecret")} value={secret} />
      <div><dt>{t("ownAssistants.method")}</dt><dd><code dir="ltr">{client.auth_method}</code></dd></div>
    </dl>
    <button type="button" className="primary-button" onClick={onDone}>{t("ownAssistants.done")}</button>
  </div>;
}
