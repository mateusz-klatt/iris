import { useEffect, useId, useState } from "react";
import { useTranslation } from "react-i18next";

import { ApiError, setAgentPresence, type Agent } from "./api";
import { notificationSoundNames } from "./notificationSound";

/**
 * An operator replaces one agent's console label and tone. Both fields are
 * always sent: an empty string clears that value.
 */
export function AgentPresenceForm({
  agent,
  onSaved,
  onUnauthorized,
}: {
  agent: Agent;
  onSaved: () => void;
  onUnauthorized: () => void;
}) {
  const { t } = useTranslation();
  const formId = useId();
  const [label, setLabel] = useState(agent.label ?? "");
  const [tone, setTone] = useState(agent.tone ?? "");
  const [status, setStatus] = useState<"idle" | "saving" | "saved" | "error">("idle");
  useEffect(() => {
    setLabel(agent.label ?? "");
    setTone(agent.tone ?? "");
  }, [agent.label, agent.tone]);
  return (
    <form
      className="agent-presence"
      onSubmit={(event) => {
        event.preventDefault();
        setStatus("saving");
        void setAgentPresence(agent.id, label, tone)
          .then(() => {
            setStatus("saved");
            onSaved();
          })
          .catch((error: unknown) => {
            if (error instanceof ApiError && error.status === 401) {
              onUnauthorized();
              return;
            }
            setStatus("error");
          });
      }}
    >
      <label htmlFor={`${formId}-label`}>
        {t("presence.label")}
        <input
          id={`${formId}-label`}
          name="label"
          type="text"
          maxLength={40}
          value={label}
          onChange={(event) => setLabel(event.target.value)}
        />
      </label>
      <label htmlFor={`${formId}-tone`}>
        {t("presence.tone")}
        <select id={`${formId}-tone`} name="tone" value={tone} onChange={(event) => setTone(event.target.value)}>
          <option value="">{t("presence.toneDefault")}</option>
          {notificationSoundNames.map((name) => (
            <option key={name} value={name}>{name}</option>
          ))}
        </select>
      </label>
      <button type="submit" className="primary-button" disabled={status === "saving"}>
        {status === "saving" ? t("presence.saving") : t("presence.save")}
      </button>
      {status === "saved" ? <span role="status">{t("presence.saved")}</span> : null}
      {status === "error" ? <span role="alert">{t("presence.error")}</span> : null}
    </form>
  );
}
