import { useId, useState } from "react";
import { useTranslation } from "react-i18next";
import type { Agent } from "./api";
import { AgentName } from "./AgentName";
import { InactiveAgentsControls } from "./InactiveAgentsControls";

type Grouping = "project" | "host" | "client";

export function RecipientPicker({
  agents,
  awaited = [],
  named = (ids) => ids,
  selected,
  onChange,
  allowHuman = true,
  scopes = {},
  projects = {},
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
  /** Selected agents that the hub has yet to answer about. They aren't missing before it did. */
  awaited?: string[];
  /** What to call selected agents that can't be chosen, for example because this account only reads there. */
  named?: (ids: string[]) => string[];
  selected: string[];
  onChange: (ids: string[]) => void;
  allowHuman?: boolean;
  describedBy?: string;
  /** Labels by repository id for agents whose record is not a project, such as a host's context
   * of sessions outside git (ADR 034). */
  scopes?: Record<string, string>;
  /** The name of every repository by its id, for the groups. */
  projects?: Record<string, string>;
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
  const [grouping, setGrouping] = useState<Grouping>("project");
  const query = searchQuery ?? localQuery;
  const inactive = showInactive ?? localInactive;
  const pickerId = useId();
  const search = `${pickerId}-search`;
  // Inactive agents are listed on request; an agent already chosen stays listed either way.
  const listed = agents.filter((agent) => inactive || agent.state === "active" || selected.includes(agent.id));
  const found = (text: string) => text.toLowerCase().includes(query.toLowerCase().trim());
  const matches = listed.filter((agent) => found(`${agent.name} ${agent.client} ${agent.host}`));
  const showHuman = allowHuman && found("human");
  const missing = selected.filter((id) => !(allowHuman && id === "human") && !awaited.includes(id) && !listed.some((agent) => agent.id === id));
  // A group is keyed by repository id, because two repositories can have the same name.
  const keyOf = (agent: Agent) => grouping === "project" ? agent.repository_id : agent[grouping];
  const titleOf = (key: string) => grouping === "project" ? projects[key] ?? key : key;
  const groups = [...new Set(matches.map(keyOf))].map((key) => ({ key, title: titleOf(key) }))
    .sort((one, other) => one.title.localeCompare(other.title));
  const shownAgentIds = matches.map((agent) => agent.id);
  const toAdd = shownAgentIds.filter((id) => !selected.includes(id));
  const option = (id: string, name: string, detail: string, label?: string) => <label key={id} className="recipient-option">
    <input id={`${pickerId}-option-${id}`} name="recipients" type="checkbox" checked={selected.includes(id)} onChange={(event) => onChange(event.target.checked ? [...selected, id] : selected.filter((other) => other !== id))} />
    <span><AgentName name={name} label={label} /><small>{detail}</small></span>
  </label>;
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
    <label className="recipient-grouping">{t("compose.groupBy")}
      <select id={`${pickerId}-grouping`} name="recipient_grouping" value={grouping} onChange={(event) => setGrouping(event.target.value as Grouping)}>
        <option value="project">{t("operator.repository")}</option>
        <option value="host">{t("operator.doctorComputer")}</option>
        <option value="client">{t("compose.groupClient")}</option>
      </select>
    </label>
    <div className="recipient-options">
      {showHuman ? option("human", "human", "human") : null}
      {groups.map(({ key, title }, index) => {
        const members = listed.filter((agent) => keyOf(agent) === key);
        const chosen = members.filter((agent) => selected.includes(agent.id)).length;
        const heading = `${pickerId}-group-${index}`;
        return <div key={key} role="group" aria-labelledby={heading} className="recipient-group">
          <p id={heading} className="recipient-group-title" data-chosen={chosen > 0 ? "yes" : "no"}><bdi>{title}</bdi> <span>{chosen} / {members.length}</span></p>
          {matches.filter((agent) => keyOf(agent) === key).map((agent) => {
            const place = grouping === "project" ? scopes[key] : projects[agent.repository_id];
            return option(agent.id, agent.name, place === undefined ? agent.id : `${place} · ${agent.id}`, agent.label);
          })}
        </div>;
      })}
    </div>
    {matches.length === 0 && !showHuman ? <p>{t("compose.noRecipientResults")}</p> : null}
    {missing.length > 0 ? <p role="alert">{t("compose.directory.refreshed")} {t("compose.clearRecipients")}: {named(missing).join(", ")}</p> : null}
    {shownAgentIds.length > 0 || selected.length > 0 ? <div className="recipient-picker-actions">
      {shownAgentIds.length > 0 ? <button type="button" className="secondary-button" disabled={toAdd.length === 0} onClick={() => onChange([...selected, ...toAdd])}>{t("compose.selectAllShown")}</button> : null}
      {selected.length > 0 ? <button type="button" className="secondary-button" onClick={() => onChange([])}>{t("compose.clearRecipients")}</button> : null}
    </div> : null}
  </fieldset>;
}
