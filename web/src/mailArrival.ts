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
 * The tone for any visible message. Only the sender's chosen tone, or the
 * sender's stable tone, is used. A message body is not an input.
 */
export function recentMailTone(
  mail: { sender: string; sender_id?: string | null; tone?: string | null },
  agents: Agent[],
): string {
  const fromList = mailArrivalTone(
    { thread_id: "", sender: mail.sender, tone: mail.tone ?? undefined },
    agents,
  );
  // A retired agent is named "name (retired)" and is no longer on the fleet
  // list. The hub still sends sender_id when that agent's repository is
  // visible, and that id keeps the stable tone. A human row has no sender_id.
  if (isNotificationSoundName(mail.tone) || agents.some((item) => item.name === mail.sender)) {
    return fromList;
  }
  if (mail.sender_id) {
    return toneNameForAgent(mail.sender_id, null);
  }
  return fromList;
}

/** Throttle by the sender's agent id when the hub revealed it, otherwise by hub name. */
export function toneSenderKey(mail: { sender: string; sender_id?: string }): string {
  return mail.sender_id || mail.sender;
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
