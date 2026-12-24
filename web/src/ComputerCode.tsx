import { useEffect, useRef } from "react";
import { useTranslation } from "react-i18next";

import type { IssuedHostCode } from "./accountApi";
import CopyValue from "./CopyValue";
import { focusLost } from "./focusLost";
import { formatWhen } from "./i18n";
import { Isolated } from "./SharedAuthor";
import "./account.css";

/** What the hub's list says about a code: no computer has used it, one has, or it is over. */
export type CodeState = "waiting" | "added" | "gone";

/**
 * A code that the hub has just made, and the command that asks for it (ADR 051). The code is not
 * part of the command, because a shell keeps the commands that it ran.
 */
export default function ComputerCode({ issued, state, onDone }: { issued: IssuedHostCode; state: CodeState; onDone: () => void }) {
  const { t, i18n } = useTranslation();
  const panel = useRef<HTMLDivElement>(null);
  const waiting = state === "waiting";

  useEffect(() => { panel.current!.focus(); }, []);

  // The buttons that copy go away with the code. A person who has moved on keeps their place.
  useEffect(() => { if (!waiting && focusLost(panel.current!)) panel.current!.focus(); }, [waiting]);

  return <div ref={panel} className="iris-credentials" role="group" tabIndex={-1} aria-labelledby="iris-code-heading" aria-describedby={waiting ? "iris-code-once" : undefined}>
    <h3 id="iris-code-heading"><Isolated values={{ client: issued.label }} text={(slots) => t("ownHosts.issuedTitle", slots)} /></h3>
    {waiting ? <>
      <p id="iris-code-once" className="readonly-notice">{t("ownHosts.once", { date: formatWhen(new Date(issued.expires_ms).toISOString(), i18n.language) })}</p>
      <p>{t("ownHosts.issuedHint")}</p>
      <dl className="account-facts">
        <CopyValue id="iris-code-command" label={t("ownHosts.command")} value={`iris setup --hub ${issued.hub_url ?? window.location.origin} --enroll`} />
        <CopyValue id="iris-code-value" label={t("ownHosts.codeLabel")} value={issued.code} />
      </dl>
    </> : null}
    {/* Always present, so that a screen reader hears its text arrive. */}
    <p role="status">{waiting ? "" : <Isolated values={{ client: issued.label }} text={(slots) => t(`ownHosts.${state}`, slots)} />}</p>
    <button type="button" className="primary-button" onClick={onDone}>{t("ownAssistants.done")}</button>
  </div>;
}
