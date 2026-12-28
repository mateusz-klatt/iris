import { useTranslation } from "react-i18next";

import type { Resource } from "./api";
import { AgentName } from "./AgentName";
import { Expiry } from "./Expiry";
import { useNow } from "./useNow";

/**
 * The names of things that agents share, such as a computer for heavy work. Each is free or reserved by
 * one session (ADR 056). A free one can be removed, and a reserved one can be revoked.
 */
export function ResourcesPanel({
  resources,
  projectName,
  changing,
  onRevoke,
  onRemove,
}: {
  resources: Resource[];
  projectName: (id: string) => string;
  /** The fence or the name whose button waits for the hub. */
  changing: number | string | null;
  onRevoke: (fence: number) => void;
  onRemove: (name: string) => void;
}) {
  const { t, i18n } = useTranslation();
  const now = useNow(resources.some(({ fence }) => fence !== undefined));

  return (
    <article className="panel resources-panel" aria-labelledby="iris-resources-title">
      <div className="panel-heading">
        <h2 id="iris-resources-title">{t("resources.title")}</h2>
      </div>
      <p>{t("resources.hint")}</p>
      {resources.length === 0 ? <p>{t("operator.none")}</p> : (
        <ul className="claim-list">
          {resources.map((resource) => {
            const id = `iris-resource-${resource.resource}`;
            return (
              <li key={id} className="claim-row" data-fence={resource.fence}>
                <div>
                  <strong id={id}>{resource.resource}</strong>
                  {resource.fence === undefined ? null : (
                    <small>
                      {projectName(resource.repository_id)} · <AgentName name={resource.holder} label={resource.holder_label} /> · {t("operator.claimOnHost", { host: resource.host })}
                      {resource.waiting === undefined ? null : ` · ${t("resources.waiting", { number: resource.waiting })}`}
                    </small>
                  )}
                </div>
                {resource.fence === undefined ? (
                  <>
                    <span className="claim-left">{t("resources.free")}</span>
                    <button type="button" className="secondary-button" aria-describedby={id} disabled={changing === resource.resource} onClick={() => onRemove(resource.resource)}>
                      {t("ownAssistants.remove")}
                    </button>
                  </>
                ) : (
                  <>
                    <Expiry at={resource.expires_at} now={now} locale={i18n.language} />
                    <button type="button" className="primary-button" aria-describedby={id} disabled={changing === resource.fence} onClick={() => onRevoke(resource.fence)}>
                      {changing === resource.fence ? t("operator.revoking") : t("operator.revoke")}
                    </button>
                  </>
                )}
              </li>
            );
          })}
        </ul>
      )}
    </article>
  );
}
