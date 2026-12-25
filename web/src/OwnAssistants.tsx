import { useCallback, useRef, useState } from "react";
import { useTranslation } from "react-i18next";

import { listOwnAssistants, removeOwnAssistant, type OwnAssistant } from "./accountApi";
import AddAssistant from "./AddAssistant";
import AssistantCard, { type AssistantCardOwner, type AssistantRow } from "./AssistantCard";
import AssistantCredentials, { type IssuedAssistant } from "./AssistantCredentials";
import { callbackHost } from "./callbackHost";
import { Isolated } from "./SharedAuthor";

function Registration({ assistant }: { assistant: OwnAssistant }) {
  const { t } = useTranslation();
  const host = assistant.redirect_uris.map((uri) => callbackHost(uri) ?? uri).join(", ");
  return <>
    <p><Isolated values={{ host }} text={(slots) => t("ownAssistants.callback", slots)} /></p>
    <p>{t("ownAssistants.connections", { count: assistant.grants })}</p>
  </>;
}

/**
 * The assistants that the person added (ADR 050), and the form that adds one. The list is shown
 * without `--connector-self-register` too: turning it off removes nothing.
 */
export default function OwnAssistants({ onHasOwn, ...props }: AssistantCardOwner & { onHasOwn?: (has: boolean) => void }) {
  const { session, onChanged, onSignedOut } = props;
  // The secret is here and nowhere else, so it is gone when the person closes it or leaves.
  const [issued, setIssued] = useState<IssuedAssistant | null>(null);
  const heading = useRef<HTMLHeadingElement>(null);
  const serverURL = session.connector_self_register ? session.connector_mcp_url : undefined;
  const load = useCallback(async (signal: AbortSignal): Promise<AssistantRow[]> => {
    const list = await listOwnAssistants(signal);
    signal.throwIfAborted();
    onHasOwn?.(list.length > 0);
    return list.map((assistant) => ({
      id: assistant.client_id, client: assistant.client_id, name: assistant.name, since: assistant.created_ms, details: <Registration assistant={assistant} />,
    }));
  }, [onHasOwn]);

  return <AssistantCard {...props} texts="ownAssistants" action="remove" done="removed" note="review" hideEmpty={serverURL === undefined} heading={heading} load={load} end={({ id }) => removeOwnAssistant(id)}>
    {issued !== null ? <AssistantCredentials {...issued} onDone={() => { heading.current!.focus(); setIssued(null); }} />
      : serverURL !== undefined ? <AddAssistant session={session} serverURL={serverURL} onIssued={(next) => { setIssued(next); onChanged(); }} onUnsure={onChanged} onSignedOut={onSignedOut} /> : null}
  </AssistantCard>;
}
