import type { TFunction } from "i18next";

import type { Agent, NewestMail } from "./api";
import { withAgentLabel } from "./agentLabel";
import { isNotificationSoundName, toneNameForAgent } from "./notificationSound";

/**
 * Plain text for the live announcement. A label is untrusted and is never Markdown.
 * The hub name comes first, the same way the rest of the console shows it.
 */
export function mailArrivalSender(mail: NewestMail | undefined): string {
  if (mail === undefined) {
    return "";
  }
  return withAgentLabel(mail.sender, mail.label);
}

/**
 * The tone for mail addressed to the person. A chosen tone wins. Otherwise the
 * agent id picks a stable one. An unknown sender, including a cross-repository
 * envelope the account cannot match, uses the default chime.
 */
export function mailArrivalTone(mail: NewestMail | undefined, agents: Agent[]): string {
  const chosen = mail?.tone;
  if (isNotificationSoundName(chosen)) {
    return chosen;
  }
  const agent = agents.find((item) => item.name === mail?.sender);
  if (agent !== undefined) {
    return toneNameForAgent(agent.id, agent.tone);
  }
  return "chime";
}

export function mailArrivalMessage(sender: string, count: number, t: TFunction): string {
  if (sender === "") {
    return count === 1 ? t("arrival.unnamed") : t("arrival.unnamedMany", { count });
  }
  return count === 1 ? t("arrival.one", { sender }) : t("arrival.many", { sender, count });
}
