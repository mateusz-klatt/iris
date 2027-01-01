import { useId, useState } from "react";
import { useTranslation } from "react-i18next";

import { Deletion } from "./HandoffOperator";
import { Status, Unsaved } from "./HandoffParts";
import { previewHandoffsPurge, purgeHandoffs, shareHandoffs, type HandoffsPage, type HandoffSharing } from "./notesApi";
import { useNoteChange } from "./useNoteChange";

const choices = [
  ["update", "handoffs.sharingUpdate"],
  ["read", "handoffs.sharingRead"],
  ["off", "handoffs.sharingOff"],
] as const;

/** What agents and assistants may do with a repository's handoffs. */
export function Sharing({ repositoryId, page, current, onSaved }: { repositoryId: string; page: HandoffsPage; current: boolean; onSaved: () => void }) {
  const { t } = useTranslation();
  const change = useNoteChange();
  // A choice holds until the list is read again, and then the hub's value is shown.
  const [chosen, setChosen] = useState<{ page: HandoffsPage; sharing: HandoffSharing } | null>(null);
  const [saved, setSaved] = useState(false);
  const hint = useId();
  const sharing = chosen?.page === page ? chosen.sharing : page.sharing;
  const save = () => {
    setSaved(false);
    void change.run(() => shareHandoffs({ repository_id: repositoryId, stream: page.stream, sharing }), () => {
      setSaved(true);
      onSaved();
    });
  };
  return (
    <form className="settings-form handoff-form" aria-label={t("handoffs.sharing")} onSubmit={(event) => { event.preventDefault(); save(); }}>
      <fieldset className="handoff-choices" aria-describedby={hint}>
        <legend>{t("handoffs.sharing")}</legend>
        <p id={hint}>{t("handoffs.sharingHint")}</p>
        {choices.map(([value, label]) => (
          <label key={value}><input id={`iris-handoffs-sharing-${value}`} type="radio" name="sharing" value={value} checked={sharing === value} onChange={() => { setChosen({ page, sharing: value }); setSaved(false); }} /> {t(label)}</label>
        ))}
      </fieldset>
      {change.failure === null ? null : <Unsaved error={change.failure.error} subject="repository" />}
      {/* While a review is open, the operator can also confirm that nothing is shared. */}
      <button type="submit" className="primary-button" disabled={change.busy || !current || (sharing === page.sharing && !page.sharing_review)}>{t("handoffs.sharingSave")}</button>
      <Status>{saved ? t("handoffs.sharingSaved") : ""}</Status>
    </form>
  );
}

/** Deletes every handoff of a repository, also where handoffs are turned off. */
export function DeleteAll({ repositoryId, repository, onDeleted }: { repositoryId: string; repository: string; onDeleted: () => void }) {
  const { t } = useTranslation();
  return (
    <Deletion
      subject="repository" label={t("handoffs.purge")} finalLabel={t("handoffs.purgeFinal")} movedText={t("handoffs.purgeChanged")}
      question={({ count }) => t("handoffs.purgeQuestion", { number: count })}
      facts={<><dt>{t("operator.repository")}</dt><dd><bdi>{repository}</bdi></dd></>}
      preview={() => previewHandoffsPurge({ repository_id: repositoryId })}
      remove={({ stream, creation_generation }) => purgeHandoffs({ repository_id: repositoryId, stream, creation_generation })}
      onRemoved={onDeleted} onMoved={() => {}}
    />
  );
}
