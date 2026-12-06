import type { TFunction } from "i18next";

import type { Agent, NewestMail } from "./api";
import { isNotificationSoundName, toneNameForAgent } from "./notificationSound";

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

/**
 * Splits the translated arrival message around the sender slot so the hub name
 * and self-chosen agent label keep their distinct markup in every word order.
 */
export function mailArrivalParts(
  sender: string,
  count: number,
  t: TFunction,
): { before: string; after: string } | string {
  if (sender === "") {
    return count === 1 ? t("arrival.unnamed") : t("arrival.unnamedMany", { count });
  }
  const template = count === 1
    ? t("arrival.one", { sender: "\0" })
    : t("arrival.many", { sender: "\0", count });
  const parts = template.split("\0");
  return { before: parts[0]!, after: parts[1]! };
}
