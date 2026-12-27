import { useCallback, useEffect, useRef, useState } from "react";

import { listAgents, type Agent } from "./api";
import { useSteadyRead } from "./useSteadyRead";

/** How many agents one question can name. The longest page of an answer has room for them all. */
const mostAsked = 100;

/**
 * What the hub said about each agent that it was asked for: its record, or null when it has none that
 * this account may see. Undefined is a question without a usable answer. An agent without an entry
 * still waits for its first answer.
 */
type Answers = ReadonlyMap<string, Agent | null | undefined>;

const noAnswers: Answers = new Map();

async function ask(ids: string[], signal: AbortSignal): Promise<Answers> {
  const found = new Map<string, Agent>();
  for (let start = 0; start < ids.length; start += mostAsked) {
    const asked = ids.slice(start, start + mostAsked);
    const { agents } = await listAgents({ id: asked.join(","), limit: mostAsked }, signal);
    if (agents.some((agent) => !asked.includes(agent.id))) {
      // A hub up to 1.8.1 ignores the IDs and lists its first agents, which says nothing about these.
      return new Map(ids.map((id) => [id, undefined]));
    }
    for (const agent of agents) {
      found.set(agent.id, agent);
    }
  }
  return new Map(ids.map((id) => [id, found.get(id) ?? null]));
}

export interface ChosenAgents {
  /** The loaded agents, with the chosen ones as the hub last described them. */
  agents: Agent[];
  /** Chosen agents of which nothing is known until the hub answers. */
  awaited: string[];
}

/**
 * Keeps the agents that a form has chosen. The overview lists only active agents and those with unread
 * mail, and the pages of inactive ones come and go with a search, so a chosen agent can drop out of
 * both. The hub is asked about those that the overview doesn't list, when the choice changes and at
 * every new overview (order).
 *
 * Its answer counts more than a page that was loaded earlier: an agent that it no longer has is gone.
 * Until the first answer an agent keeps the record that the form last had of it. Only forms may use the
 * result. A suggested reply follows the loaded agents, and an answer must not write it anew.
 */
export function useChosenAgents(chosen: string[], loaded: Agent[], overview: Agent[], order: number): ChosenAgents {
  const [answers, setAnswers] = useState(noAnswers);
  const ids = chosen.filter((id) => id !== "human" && !overview.some((agent) => agent.id === id));
  const question = ids.join(",");
  const read = useCallback(async (signal: AbortSignal) => {
    const asked = question.split(",");
    try {
      setAnswers(await ask(asked, signal));
    } catch {
      if (!signal.aborted) {
        setAnswers((earlier) => new Map(asked.map((id) => [id, earlier.get(id)])));
      }
    }
  }, [question]);
  useSteadyRead(question === "" ? null : read, order);
  useEffect(() => {
    // An agent that is chosen again later is asked for again.
    if (question === "") {
      setAnswers(noAnswers);
    }
  }, [question]);

  const before = useRef<Agent[]>([]);
  const agents = loaded.flatMap((agent) => {
    const answer = ids.includes(agent.id) ? answers.get(agent.id) : undefined;
    return answer === null ? [] : [answer ?? agent];
  });
  const awaited: string[] = [];
  for (const id of ids.filter((asked) => !loaded.some((agent) => agent.id === asked))) {
    const waits = !answers.has(id);
    const record = waits ? before.current.find((agent) => agent.id === id) : answers.get(id);
    if (record) {
      agents.push(record);
    } else if (waits) {
      awaited.push(id);
    }
  }
  useEffect(() => {
    before.current = agents;
  });
  return { agents, awaited };
}
