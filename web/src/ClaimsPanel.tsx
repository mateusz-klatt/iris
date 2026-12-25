import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";

import type { Claim, Repository } from "./api";
import { claimAutoScopeText, claimEffectiveText, claimLocation } from "./claimScope";
import { second, timeLeft } from "./timeLeft";
import { AgentName } from "./AgentName";
import { consoleLabel } from "./consoleText";

// The claims panel: every live claim, narrowed by repository, holder and path, each with the
// time left on it. Rows stack, so a long path and holder fit a phone without a table to scroll.

// Expiry shows the time left on a claim, "Expired" after it, and a time it cannot read as given.
function Expiry({ at, now, locale }: { at: string; now: number; locale: string }) {
  const { t } = useTranslation();
  const left = timeLeft(at, now, locale);
  if (left === undefined) {
    return <span className="claim-left">{at}</span>;
  }
  return (
    <time className="claim-left" dateTime={at} title={new Date(at).toLocaleString(locale)} data-expired={left === null ? "yes" : "no"}>
      {left ?? t("operator.claimExpired")}
    </time>
  );
}

// options lists the distinct values present in the order of their labels, keeping the chosen
// one even after its last claim ends, so the filter still says what it filters by.
function options(values: string[], chosen: string, label: (value: string) => string = (value) => value): string[] {
  const set = new Set(values);
  if (chosen !== "") {
    set.add(chosen);
  }
  return [...set].sort((a, b) => label(a).localeCompare(label(b)));
}

export function ClaimScopeLine({ name, scope }: { name?: string; scope?: string }) {
  const { t } = useTranslation();
  const label = claimAutoScopeText(scope, t);
  return (
    <p className="claim-scope">
      <span>{name === undefined ? label : `${name} · ${label}`}</span>
      {scope === "worktree" ? <small>{t("operator.claimAutoScopeWorktreeLimit")}</small> : null}
    </p>
  );
}

export function ClaimsPanel({
  claims,
  repositories,
  revoking,
  onRevoke,
  canRevoke = true,
}: {
  claims: Claim[];
  repositories: Repository[];
  revoking: number | null;
  onRevoke: (fence: number) => void;
  canRevoke?: boolean;
}) {
  const { t, i18n } = useTranslation();
  const [repository, setRepository] = useState("");
  const [holder, setHolder] = useState("");
  const [path, setPath] = useState("");
  const [now, setNow] = useState(() => Date.now());
  const counting = claims.some((claim) => claim.expires_at !== null);

  useEffect(() => {
    if (!counting) {
      return undefined;
    }
    const timer = window.setInterval(() => setNow(Date.now()), second);
    return () => window.clearInterval(timer);
  }, [counting]);

  const nameOf = (id: string) => repositories.find((item) => item.id === id)?.name ?? id;
  const projects = repositories.filter((item) => item.kind !== "outside");
  const needle = path.trim().toLowerCase();
  const shown = claims.filter(
    (claim) =>
      (repository === "" || claim.repository_id === repository) &&
      (holder === "" || claim.holder === holder) &&
      (needle === "" || claim.path.toLowerCase().includes(needle)),
  );

  return (
    <article className="panel claims-panel">
      <div className="panel-heading">
        <h2>{t("operator.claims")}</h2>
      </div>
      {projects.length === 0 ? null : (
        <div className="claim-scopes" role="region" aria-label={t("operator.claimAutoScope")}>
          {projects.map((item) => (
            <ClaimScopeLine key={item.id} name={item.name || item.id} scope={item.claim_auto_scope} />
          ))}
        </div>
      )}
      {claims.length === 0 ? (
        <p>{t("operator.none")}</p>
      ) : (
        <>
          <div className="claim-filters" role="group" aria-label={t("operator.claimFilters")}>
            <label>
              {t("operator.repository")}
              <select id="iris-claims-repository" name="claims_repository" value={repository} onChange={(event) => setRepository(event.target.value)}>
                <option value="">{t("operator.all")}</option>
                {options(
                  claims.map((claim) => claim.repository_id),
                  repository,
                  nameOf,
                ).map((id) => (
                  <option key={id} value={id}>
                    {nameOf(id)}
                  </option>
                ))}
              </select>
            </label>
            <label>
              {t("reservations.holder")}
              <select id="iris-claims-holder" name="claims_holder" value={holder} onChange={(event) => setHolder(event.target.value)}>
                <option value="">{t("operator.all")}</option>
                {options(
                  claims.map((claim) => claim.holder),
                  holder,
                ).map((name) => (
                  <option key={name} value={name}>
                    {name}
                  </option>
                ))}
              </select>
            </label>
            <label>
              {t("reservations.path")}
              <input id="iris-claims-path" name="claims_path" type="search" value={path} onChange={(event) => setPath(event.target.value)} />
            </label>
          </div>
          {shown.length === 0 ? (
            <p role="status">{t("operator.noClaimsMatch")}</p>
          ) : (
            <ul className="claim-list">
              {shown.map((claim) => {
                const { fence } = claim;
                const rowKey = fence ?? [claim.repository_id, claim.holder, claim.kind, claim.path, claim.worktree_path, claim.branch, claim.host].join("\0");
                return (
                <li key={rowKey} className="claim-row" data-fence={fence}>
                  <div>
                    <strong>{claim.path}</strong>
                    <small>
                      {nameOf(claim.repository_id)} · <AgentName name={claim.holder} label={claim.holder_label} /> · {consoleLabel("claim", claim.kind, t)}
                      {` · ${claimLocation(claim, claims, t)} · ${claimEffectiveText(claim.effective_scope, t)}`}
                    </small>
                  </div>
                  {claim.expires_at === null ? (
                    <span className="claim-left">{t("operator.none")}</span>
                  ) : (
                    <Expiry at={claim.expires_at} now={now} locale={i18n.language} />
                  )}
                  {canRevoke && fence !== undefined ? <button type="button" className="primary-button" disabled={revoking === fence} onClick={() => onRevoke(fence)}>
                    {revoking === fence ? t("operator.revoking") : t("operator.revoke")}
                  </button> : null}
                </li>
                );
              })}
            </ul>
          )}
        </>
      )}
    </article>
  );
}
