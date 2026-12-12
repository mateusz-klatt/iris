import { useId, useState } from "react";
import { useTranslation } from "react-i18next";

import type { Person } from "./api";
import { personName } from "./people";
import { Isolated } from "./SharedAuthor";

/** Chooses the people a message names (ADR 046), and says that such mail is not private. */
export function PeoplePicker({ repositoryId, people, failed, me, selected, onChange, describedBy }: {
  /** The repository the message is sent from. Empty when none is chosen, so nobody can be named. */
  repositoryId: string;
  people: Person[] | null;
  failed: boolean;
  /** The reader's own account, who may be named too. */
  me: string;
  selected: string[];
  onChange: (ids: string[]) => void;
  describedBy?: string;
}) {
  const { t } = useTranslation();
  const [query, setQuery] = useState("");
  const pickerId = useId();
  const needle = query.toLowerCase().trim();
  const listed = people ?? [];
  const matches = listed.filter((person) => `${person.display_name} ${person.username}`.toLowerCase().includes(needle));
  // Until the list loads, a choice cannot be judged. Without a repository none can be kept.
  const missing = (people !== null || repositoryId === "") && selected.some((id) => !listed.some((person) => person.id === id));
  return <fieldset className="recipient-picker" aria-describedby={describedBy}>
    <legend>{t("admin.usersTitle")}</legend>
    <p>{t("people.notPrivate")}</p>
    {repositoryId === "" ? <p>{t("people.needRepository")}</p> : <>
      <label htmlFor={`${pickerId}-search`}>{t("people.search")}</label>
      <input id={`${pickerId}-search`} name="people_search" type="search" value={query} onChange={(event) => setQuery(event.target.value)} />
      <div className="recipient-options">
        {matches.map((person) => <label key={person.id} className="recipient-option">
          <input id={`${pickerId}-option-${person.id}`} name="people" type="checkbox" checked={selected.includes(person.id)} onChange={(event) => onChange(event.target.checked ? [...selected, person.id] : selected.filter((id) => id !== person.id))} />
          <span>{person.id === me ? <Isolated values={{ name: personName(person) }} text={(slots) => t("people.you", slots)} /> : <bdi>{personName(person)}</bdi>}<small>{person.username}</small></span>
        </label>)}
      </div>
      {failed ? <p role="alert">{t("operator.loadError")}</p> : people !== null && matches.length === 0 ? <p>{t("people.empty")}</p> : null}
    </>}
    {missing ? <p role="alert">{t("people.missing")}</p> : null}
    {selected.length > 0 ? <div className="recipient-picker-actions">
      <button type="button" className="secondary-button" onClick={() => onChange([])}>{t("compose.clearRecipients")}</button>
    </div> : null}
  </fieldset>;
}
