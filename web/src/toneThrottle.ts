/**
 * Spacing for console tones.
 *
 * A burst of messages must not stack into one chord, and one busy sender must
 * not repeat on every line. A tone that does not fit the sender gap is dropped.
 * The next sender waits out the global gap instead of being dropped.
 */

/** At most one tone per sender inside this window. */
export const toneSenderGapMs = 5_000;

/** The shortest time between two tones, whoever sent them. */
export const toneGlobalGapMs = 400;

export interface ToneRequest {
  sender: string;
  tone: string;
}

export interface PlannedTone extends ToneRequest {
  at: number;
}

export interface ToneThrottleState {
  lastGlobal: number | null;
  lastBySender: Record<string, number>;
}

export function emptyToneThrottle(): ToneThrottleState {
  return { lastGlobal: null, lastBySender: {} };
}

/**
 * Plan `requests` in order. `now` is the earliest a tone may start. The returned
 * state is a copy: the input is left unchanged.
 */
export function planTones(
  state: ToneThrottleState,
  requests: readonly ToneRequest[],
  now: number,
): { state: ToneThrottleState; planned: PlannedTone[] } {
  const senderGapMs = toneSenderGapMs;
  const globalGapMs = toneGlobalGapMs;
  const lastBySender = { ...state.lastBySender };
  let lastGlobal = state.lastGlobal;
  let slot = now;
  if (lastGlobal !== null && slot < lastGlobal + globalGapMs) {
    slot = lastGlobal + globalGapMs;
  }
  const planned: PlannedTone[] = [];
  const senders = new Set<string>();
  for (const request of requests) {
    // A long queue can span the sender gap. Each sender still gets one slot per batch.
    if (senders.has(request.sender)) {
      continue;
    }
    senders.add(request.sender);
    const heard = lastBySender[request.sender];
    if (heard !== undefined && slot < heard + senderGapMs) {
      continue;
    }
    planned.push({ sender: request.sender, tone: request.tone, at: slot });
    lastBySender[request.sender] = slot;
    lastGlobal = slot;
    slot += globalGapMs;
  }
  return { state: { lastGlobal, lastBySender }, planned };
}
