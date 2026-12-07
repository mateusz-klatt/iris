import { useTranslation } from "react-i18next";

import { visibleAgentLabel } from "./agentLabel";
import { mailArrivalParts } from "./mailArrival";

/**
 * Renders an agent's hub name and, when present on a non-human agent, its
 * self-chosen console label in structurally distinct markup so an untrusted
 * label cannot impersonate a verified console person.
 */
export function AgentName({ name, label }: { name: string; label?: string }) {
  const { t } = useTranslation();
  const shown = visibleAgentLabel(name, label);
  if (shown === undefined) {
    return <>{name}</>;
  }
  const description = t("presence.selfChosenLabel");
  return (
    <span className="agent-name">
      {name}{" "}
      <span className="sr-only">{t("presence.agentLabelPrefix")}</span>{" "}
      <span className="agent-label" dir="auto" aria-description={description} title={description}>
        {shown}
      </span>
    </span>
  );
}

export function QuietNotice({ name, label, minutes }: { name: string; label?: string; minutes: number }) {
  const { t } = useTranslation();
  const parts = t("silence.quiet", { sender: "\0", minutes }).split("\0");
  return (
    <>
      {parts[0]}
      <AgentName name={name} label={label} />
      {parts[1]}
    </>
  );
}

export function MailArrival({ sender, label, count }: { sender: string; label?: string; count: number }) {
  const { t } = useTranslation();
  const parts = mailArrivalParts(sender, count, t);
  if (typeof parts === "string") {
    return <>{parts}</>;
  }
  return (
    <>
      {parts.before}
      <AgentName name={sender} label={label} />
      {parts.after}
    </>
  );
}
