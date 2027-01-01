import { useRef, useState } from "react";
import { useTranslation } from "react-i18next";

import { listAssistants, revokeAssistant, type AccountSession } from "./accountApi";
import AssistantCard, { type AssistantCardOwner, type AssistantRow } from "./AssistantCard";
import OwnAssistants from "./OwnAssistants";

const scopeKeys: Record<string, string> = {
  "iris.read": "connect.scopeRead",
  "iris.send": "connect.scopeSend",
  "iris.people": "connect.scopePeople",
  "iris.mark_read": "connect.scopeMarkRead",
  "iris.operate": "connect.scopeOperate",
  "iris.access": "connect.scopeAccess",
  "iris.handoffs.read": "connect.scopeHandoffsRead",
  "iris.handoffs.update": "connect.scopeHandoffsUpdate",
  offline_access: "connect.scopeOffline",
};

function Permissions({ scopes }: { scopes: string[] }) {
  const { t } = useTranslation();
  return <>
    <p>{t("assistants.permissions")}</p>
    <ul>{scopes.map((scope) => <li key={scope}>{scope in scopeKeys ? t(scopeKeys[scope]!) : scope}</li>)}</ul>
  </>;
}

async function load(signal: AbortSignal): Promise<AssistantRow[]> {
  return (await listAssistants(signal)).map(({ id, client_id, client_name, scopes, created_ms }) => ({
    id, client: client_id, name: client_name, since: created_ms, details: <Permissions scopes={scopes} />,
  }));
}

/**
 * The person's own connected assistants (ADR 045). It is shown without `--connectors` too:
 * turning connectors off revokes nothing, so a person must still be able to disconnect one.
 */
function ConnectedAssistants(props: AssistantCardOwner) {
  const heading = useRef<HTMLHeadingElement>(null);
  return <AssistantCard {...props} texts="assistants" action="disconnect" done="disconnected" heading={heading} load={load} end={({ id }) => revokeAssistant(id)} />;
}

/** The Account page's cards about assistants: those that are connected, and those the person added. */
export default function Assistants({ session, onSignedOut, onHasOwn }: { session: AccountSession; onSignedOut: () => void; onHasOwn?: (has: boolean) => void }) {
  const [revision, setRevision] = useState(0);
  const cards = { session, revision, onChanged: () => setRevision((value) => value + 1), onSignedOut };
  return <>
    <ConnectedAssistants {...cards} />
    <OwnAssistants {...cards} onHasOwn={onHasOwn} />
  </>;
}
