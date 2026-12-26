import { useId, useState } from "react";
import { useTranslation } from "react-i18next";
import type { Agent } from "./api";
import { AgentName } from "./AgentName";
import { InactiveAgentsControls } from "./InactiveAgentsControls";

export function RecipientPicker({
  agents,
  selected,
  onChange,
  allowHuman = true,
  scopes = {},
  describedBy,
  showInactive,
  searchQuery,
  onInactiveChange,
  onSearchChange,
  inactiveLoading,
  inactiveError,
  hasMoreInactive,
  onLoadMoreInactive,
  onRetryInactive,
}: {
  agents: Agent[];
  selected: string[];
  onChange: (ids: string[]) => void;
  allowHuman?: boolean;
  describedBy?: string;
  /** Labels by repository id for agents whose record is not a project, such as a host's context
   * of sessions outside git (ADR 034). */
  scopes?: Record<string, string>;
  showInactive?: boolean;
  searchQuery?: string;
  onInactiveChange?: (include: boolean) => void;
  onSearchChange?: (query: string) => void;
  inactiveLoading?: boolean;
  inactiveError?: boolean;
  hasMoreInactive?: boolean;
  onLoadMoreInactive?: () => void;
  onRetryInactive?: () => void;
}) {
  const { t } = useTranslation();
  const [localQuery, setLocalQuery] = useState("");
  const [localInactive, setLocalInactive] = useState(false);
  const query = searchQuery ?? localQuery;
  const inactive = showInactive ?? localInactive;
  const pickerId = useId();
  const search = `${pickerId}-search`;
  // Inactive agents are listed on request; an agent already chosen stays listed either way.
  const listed = agents.filter((agent) => inactive || agent.state === "active" || selected.includes(agent.id));
  const choices = [...(allowHuman ? [{ id: "human", name: "human", client: "human", host: "", repository_id: "" }] : []), ...listed];
  const matches = choices.filter((agent) => `${agent.name} ${agent.client} ${agent.host}`.toLowerCase().includes(query.toLowerCase().trim()));
  const missing = selected.filter((id) => !choices.some((agent) => agent.id === id));
  const shownAgentIds = matches.filter((agent) => agent.id !== "human").map((agent) => agent.id);
  const toAdd = shownAgentIds.filter((id) => !selected.includes(id));
  return <fieldset className="recipient-picker" aria-describedby={describedBy}>
    <legend>{t("operator.recipients")}</legend>
    <label htmlFor={search}>{t("compose.recipientSearch")}</label>
    <input id={search} name="recipient_search" type="search" value={query} onChange={(event) => {
      const next = event.target.value;
      setLocalQuery(next);
      onSearchChange?.(next);
    }} />
    <label><input id={`${pickerId}-inactive`} name="recipient_show_inactive" type="checkbox" checked={inactive} onChange={(event) => {
      const next = event.target.checked;
      setLocalInactive(next);
      onInactiveChange?.(next);
    }} />{t("console.showInactive")}</label>
    {inactive ? (
      <InactiveAgentsControls
        loading={inactiveLoading}
        error={inactiveError}
        hasMore={hasMoreInactive}
        onLoadMore={onLoadMoreInactive}
        onRetry={onRetryInactive}
      />
    ) : null}
    <div className="recipient-options">
      {matches.map((agent) => <label key={agent.id} className="recipient-option">
        <input id={`${pickerId}-option-${agent.id}`} name="recipients" type="checkbox" checked={selected.includes(agent.id)} onChange={(event) => onChange(event.target.checked ? [...selected, agent.id] : selected.filter((id) => id !== agent.id))} />
        <span><AgentName name={agent.name} label={"label" in agent ? agent.label : undefined} /><small>{scopes[agent.repository_id] === undefined ? agent.id : `${scopes[agent.repository_id]} · ${agent.id}`}</small></span>
      </label>)}
    </div>
    {matches.length === 0 ? <p>{t("compose.noRecipientResults")}</p> : null}
    {missing.length > 0 ? <p role="alert">{t("compose.directory.refreshed")} {t("compose.clearRecipients")}: {missing.join(", ")}</p> : null}
    {shownAgentIds.length > 0 || selected.length > 0 ? <div className="recipient-picker-actions">
      {shownAgentIds.length > 0 ? <button type="button" className="secondary-button" disabled={toAdd.length === 0} onClick={() => onChange([...selected, ...toAdd])}>{t("compose.selectAllShown")}</button> : null}
      {selected.length > 0 ? <button type="button" className="secondary-button" onClick={() => onChange([])}>{t("compose.clearRecipients")}</button> : null}
    </div> : null}
  </fieldset>;
}
