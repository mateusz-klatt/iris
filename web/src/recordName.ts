import type { TFunction } from "i18next";

import type { Repository } from "./api";

/**
 * The name a person reads for a record. A host's context of sessions outside git has no name of
 * its own, so it is named for its host (ADR 034).
 */
export function recordName(repository: Repository, t: TFunction): string {
  return repository.kind === "outside" ? t("console.outsideGit", { host: repository.host }) : repository.name;
}

/**
 * What a list offers to tell repositories apart. A name is enough where it is the only one of its
 * kind; the ID joins it when another repository has the same name, and stands in for an empty one.
 */
export function recordChoice(repository: Repository, all: Repository[], t: TFunction): string {
  const name = recordName(repository, t);
  if (name === "") return repository.id;
  const repeated = all.some((other) => other.id !== repository.id && recordName(other, t) === name);
  return repeated ? `${name} · ${repository.id}` : name;
}
