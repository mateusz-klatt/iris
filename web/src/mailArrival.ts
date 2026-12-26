import type { TFunction } from "i18next";

import type { Agent, NewestMail, Overview, RecentMail } from "./api";
import { isNotificationSoundName, toneNameForAgent } from "./notificationSound";

/** What the next overview is compared with. */
export interface HeardMail {
  last: Overview;
  /** The messages that the overview before that one named, or from the highest count before a stale dip. */
  before: (string | undefined)[];
  /** The listed messages that arrived while the page was open and that the reader has not read as their own. */
  arrivals: string[];
  /** Highest visible_mail count seen so far, so repeated answers from an older state keep prior knowledge. */
  high?: number;
}

/** What arrived between two overviews. */
export interface MailNews {
  last: Overview;
  /** What the hub's count rose by. Below 0 after an answer that comes late, or from a restored hub. */
  rise: number;
  /** Whether the overview's count is still below the highest visible_mail seen so far. */
  older: boolean;
  /** The listed messages that are new, newest first. */
  fresh: RecentMail[];
  /** Whether more arrived than the overview lists. */
  more: boolean;
  /** The messages that the last two overviews named. */
  known: Set<string | undefined>;
  arrivals: string[];
  /** The listed messages that the reader has read as their own. Their shared copy can still be unread. */
  seen: (string | undefined)[];
}

function namedMail({ recent_mail: recent = [], newest_mail: shared, newest_to_you: toYou }: Overview) {
  return [...recent.map(({ id }) => id), shared?.id, toYou?.id];
}

/**
 * Takes an overview into account. There is no news where the hub's count cannot say: at the first
 * overview, and from an older hub or right after it.
 *
 * Only so many of the newest are arrivals. Older mail that a new grant reveals counts as none. Mail
 * that was listed already is none either: an answer that comes late lowers the count for a moment,
 * and an older message takes the place of one that `iris admin forget` removed.
 */
export function hearMail(heard: HeardMail | null, overview: Overview): [HeardMail, MailNews | null] {
  const { recent_mail: recent = [], visible_mail: count } = overview;
  if (heard === null || heard.last.visible_mail === undefined || count === undefined) {
    return [{ last: overview, before: heard === null ? [] : namedMail(heard.last), arrivals: [], high: count }, null];
  }
  const rise = count - heard.last.visible_mail;
  const high = Math.max(heard.high!, count);
  const older = count < high;
  const lastNamed = namedMail(heard.last);
  const before = older && heard.last.visible_mail < high ? heard.before : lastNamed;
  const known = new Set([...lastNamed, ...heard.before]);
  const fresh = recent.slice(0, Math.max(0, rise)).filter(({ id }) => !known.has(id));
  // Answers from an older state of the hub do not list the newest arrivals.
  const arrivals = older
    ? [...fresh.map(({ id }) => id), ...heard.arrivals]
    : recent.filter((mail) => fresh.includes(mail) || heard.arrivals.includes(mail.id)).map(({ id }) => id);
  const seen = recent.filter((mail) => mail.to_you?.read_at).map(({ id }) => id);
  return [{ last: overview, before, arrivals, high }, { last: heard.last, rise, older, fresh, more: rise > recent.length, known, arrivals, seen }];
}

/**
 * What the newest unread message of a kind is to the page: new since the last overview, one that
 * arrived earlier while the page was open, or old. `unsure` can be new or old, so an alert for it
 * names nobody. The reader has `seen` a shared message as their own: it needs no alert, and says
 * nothing about the message that an alert names. With `none`, that is the only unread one, so no
 * alert is left to show.
 */
export type Novelty = "new" | "unsure" | "arrived" | "seen" | "none" | "old";

export interface NewUnread {
  shared: Novelty;
  toYou: Novelty;
  /** How many shared messages an alert for a new one announces. */
  count: number;
  /** Whether an alert whose message is no longer the newest unread one goes. */
  clears: boolean;
}

/**
 * Whether the newest unread message of each kind is new. Another tab can read the message that has
 * just arrived first, and an old one is then the newest unread.
 */
export function newUnread({ last, rise, older, fresh, more, known, arrivals, seen }: MailNews, overview: Overview, member: boolean): NewUnread {
  // A repository that a member has just got can show old unread mail.
  const granted = member && overview.repositories.some(({ id }) => last.repositories.every((repository) => repository.id !== id));
  const judge = (id: string | undefined, unread: number, unreadBefore: number): Novelty => {
    if (id === undefined) {
      return "old";
    }
    const isFresh = fresh.some((mail) => mail.id === id);
    if (seen.includes(id)) {
      if (unread === 1) {
        return "none";
      }
      // Other mail that came with it can be for the shared address too. The overview does not say.
      return isFresh && fresh.length > 1 ? "unsure" : "seen";
    }
    if (known.has(id)) {
      return arrivals.includes(id) ? "arrived" : "old";
    }
    if (isFresh) {
      return "new";
    }
    if (!more) {
      return "old";
    }
    // More arrived than is listed, and this one is not. An older message becomes the newest unread
    // one only after a newer one was read, and that lowers the unread number.
    return granted || unread < unreadBefore ? "unsure" : "new";
  };
  return {
    shared: judge(overview.newest_mail?.id, overview.human_unread, last.human_unread),
    toYou: judge(overview.newest_to_you?.id, overview.unread_to_you!, last.unread_to_you!),
    count: Math.max(1, Math.min(overview.human_unread - last.human_unread, more ? rise : fresh.length)),
    clears: !older,
  };
}

/** The alerts on the page: the newest new message to the shared address, and the newest one to the reader. */
export interface MailAlerts {
  shared: { id?: string; sender: string; label?: string; count: number; threadId?: string } | null;
  personal: { id: string; person: string; connector?: string; threadId?: string; repositoryId?: string } | null;
}

/** Whether something came that the reader has not been alerted to, so that it can also sound. */
export function announces(novelty: Novelty): boolean {
  return novelty === "new" || novelty === "unsure";
}

function followNewest<Alert extends { id?: string }>(alert: Alert | null, id: string | undefined, novelty: Novelty, clears: boolean, raise: () => Alert): Alert | null {
  if (announces(novelty)) {
    return raise();
  }
  if (!clears || novelty === "seen" || (novelty !== "none" && alert?.id === id)) {
    return alert;
  }
  return novelty === "arrived" ? raise() : null;
}

/**
 * The alerts after an overview. Each one names the newest unread message of its kind that arrived
 * while the page was open, and goes when that is read, here or elsewhere. One message has one alert
 * at a time: its shared one can follow when the personal alert moves on to a newer message.
 */
export function nextAlerts(alerts: MailAlerts, overview: Overview, unread: NewUnread): MailAlerts {
  const { newest_mail: mail, newest_to_you: toYou } = overview;
  const shared = followNewest(alerts.shared, mail?.id, unread.shared, unread.clears, () => {
    const named = unread.shared === "unsure" ? undefined : mail;
    return {
      id: mail?.id,
      sender: named?.sender ?? "",
      label: named?.label,
      count: unread.shared === "new" ? unread.count : 1,
      threadId: named?.thread_id,
    };
  });
  const personal = followNewest(alerts.personal, toYou?.id, unread.toYou, unread.clears, () => {
    const { id, sender_display_name: name, sender_username: username, sender_connector: connector, thread_id: threadId, repository_id: repositoryId } = toYou!;
    return unread.toYou === "unsure" ? { id, person: "" } : { id, person: name || username, connector, threadId, repositoryId };
  });
  const same = shared?.count === 1 && shared.id !== undefined && shared.id === personal?.id;
  return { shared: same ? null : shared, personal };
}

/**
 * The tone for mail addressed to the person. A chosen tone wins. Otherwise the
 * agent id picks a stable one (falling back to recent_mail.sender_id when a
 * compact overview omitted an inactive zero-unread sender from overview.agents).
 * An unknown sender, including a cross-repository envelope the account cannot
 * match, uses the default chime.
 */
export function mailArrivalTone(
  mail: NewestMail | undefined,
  agents: Agent[],
  recent: RecentMail[] = [],
): string {
  const chosen = mail?.tone;
  if (isNotificationSoundName(chosen)) {
    return chosen;
  }
  const agent = agents.find((item) => item.name === mail?.sender);
  if (agent !== undefined) {
    return toneNameForAgent(agent.id, agent.tone);
  }
  const recentSenderId = mail?.id === undefined
    ? undefined
    : recent.find((item) => item.id === mail.id)?.sender_id;
  if (recentSenderId) {
    return toneNameForAgent(recentSenderId, null);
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
