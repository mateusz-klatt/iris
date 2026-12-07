/**
 * An opt-in notice when an active agent has been quiet.
 *
 * Quiet means none of the times the hub already records — last seen, hook,
 * watch, or a message the agent sent — is inside the threshold. The console
 * cannot see work that never reaches the hub. This is advice, not a health check.
 */

export const silencePreferenceKey = "irisSilence";
export const silenceMinutesKey = "irisSilenceMinutes";
export const defaultSilenceMinutes = 30;

type SilenceStorage = Pick<Storage, "getItem"> & Partial<Pick<Storage, "setItem">>;

export function silenceEnabled(
  storage: SilenceStorage | undefined = globalThis.localStorage,
): boolean {
  try {
    return storage?.getItem(silencePreferenceKey) === "on";
  } catch {
    return false;
  }
}

export function setSilenceEnabled(
  on: boolean,
  storage: SilenceStorage | undefined = globalThis.localStorage,
): void {
  try {
    storage?.setItem?.(silencePreferenceKey, on ? "on" : "off");
  } catch {
    // The button still shows the choice for this visit.
  }
}

export function silenceMinutes(
  storage: SilenceStorage | undefined = globalThis.localStorage,
): number {
  try {
    const parsed = Number(storage?.getItem(silenceMinutesKey));
    if (!Number.isInteger(parsed) || parsed < 1) {
      return defaultSilenceMinutes;
    }
    return parsed;
  } catch {
    return defaultSilenceMinutes;
  }
}

export function setSilenceMinutes(
  minutes: number,
  storage: SilenceStorage | undefined = globalThis.localStorage,
): void {
  if (!Number.isInteger(minutes) || minutes < 1) {
    return;
  }
  try {
    storage?.setItem?.(silenceMinutesKey, String(minutes));
  } catch {
    // Keep the number on screen even when it cannot be stored.
  }
}

export interface SilenceAgent {
  id: string;
  name: string;
  state: string;
  last_seen: string | null;
  hook_seen?: string | null;
  watch_seen?: string | null;
  last_sent?: string | null;
  label?: string;
  tone?: string;
}

export interface QuietAgent {
  id: string;
  name: string;
  label?: string;
  tone?: string;
  /** Whole minutes since the newest hub signal. */
  quietMinutes: number;
  activityMs: number;
}

function parsedTime(value: string | null | undefined): number | null {
  if (value === undefined || value === null || value === "") {
    return null;
  }
  const parsed = Date.parse(value);
  return Number.isFinite(parsed) ? parsed : null;
}

/** Newest hub signal for the agent, or null when the hub has no time at all. */
export function activityMs(agent: SilenceAgent): number | null {
  const times = [agent.last_seen, agent.hook_seen, agent.watch_seen, agent.last_sent]
    .map(parsedTime)
    .filter((value): value is number => value !== null);
  if (times.length === 0) {
    return null;
  }
  return Math.max(...times);
}

/**
 * Active agents whose newest hub signal is at least `thresholdMinutes` old.
 * Ended, offline and any other state are omitted. An agent with no signal is
 * omitted too: there is no moment to measure the quiet from.
 */
export function quietAgents(
  agents: readonly SilenceAgent[],
  now: number,
  thresholdMinutes: number,
): QuietAgent[] {
  const thresholdMs = thresholdMinutes * 60_000;
  const quiet: QuietAgent[] = [];
  for (const agent of agents) {
    if (agent.state !== "active") {
      continue;
    }
    const heard = activityMs(agent);
    if (heard === null || now - heard < thresholdMs) {
      continue;
    }
    quiet.push({
      id: agent.id,
      name: agent.name,
      label: agent.label,
      tone: agent.tone,
      quietMinutes: Math.floor((now - heard) / 60_000),
      activityMs: heard,
    });
  }
  return quiet;
}
