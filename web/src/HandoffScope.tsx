import { useId, useState } from "react";
import { useTranslation } from "react-i18next";

import { Deletion } from "./HandoffOperator";
import { RepositoryRow, Status, Unsaved } from "./HandoffParts";
import { previewHandoffsPurge, purgeHandoffs, shareHandoffs, type HandoffsPage, type HandoffSharing, type NoteScope, type RepositoryScope } from "./notesApi";
import { noteWords } from "./noteWords";
import { useNoteChange } from "./useNoteChange";

const choices = [
  ["update", "handoffs.sharingUpdate"],
  ["read", "handoffs.sharingRead"],
  ["off", "handoffs.sharingOff"],
] as const;

/** What agents and assistants may do with a repository's handoffs. */
interface SharingProps {
  scope: RepositoryScope;
  page: HandoffsPage;
  current: boolean;
  /** Reads the list again. */
  onSaved: () => void;
  /** Called after a refusal that can mean that the person may no longer read the list. */
  onLost: () => void;
}

export function Sharing({ scope, page, current, onSaved, onLost }: SharingProps) {
  const { t } = useTranslation();
  const change = useNoteChange(onLost);
  // A choice holds until the list is read again, and then the hub's value is shown.
  const [chosen, setChosen] = useState<{ page: HandoffsPage; sharing: HandoffSharing } | null>(null);
  const [saved, setSaved] = useState(false);
  const hint = useId();
  const sharing = chosen?.page === page ? chosen.sharing : page.sharing;
  const save = () => {
    setSaved(false);
    void change.run(() => shareHandoffs(scope, { stream: page.stream, sharing }), () => {
      setSaved(true);
      onSaved();
    }, { onUnsure: onSaved });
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
      {change.failure === null ? null : <Unsaved error={change.failure.error} kind={scope.kind} subject="scope" />}
      {/* While a review is open, the operator can also confirm that nothing is shared. */}
      <button type="submit" className="primary-button" disabled={change.busy || !current || (sharing === page.sharing && !page.sharing_review)}>{t("handoffs.sharingSave")}</button>
      <Status>{saved ? t("handoffs.sharingSaved") : ""}</Status>
    </form>
  );
}

/**
 * Ends the sharing of a repository whose list the hub doesn't show now. The hub refuses everything
 * there except a deletion and less sharing, so nobody has to wait to take access away.
 */
export function StopSharing({ scope, onLost }: { scope: RepositoryScope; onLost: () => void }) {
  const { t } = useTranslation();
  const change = useNoteChange(onLost);
  const [stopped, setStopped] = useState(false);
  const stop = () => {
    setStopped(false);
    void change.run(async () => {
      // The list would have named the stream. The preview of a deletion is the other answer that does.
      const { stream } = await previewHandoffsPurge(scope);
      return shareHandoffs(scope, { stream, sharing: "off" });
    }, () => setStopped(true));
  };
  return (
    <div className="handoff-deletion">
      <p>{t("handoffs.sharingStopHint")}</p>
      <button type="button" className="secondary-button" disabled={change.busy} onClick={stop}>{t("handoffs.sharingStop")}</button>
      {change.failure === null ? null : <Unsaved error={change.failure.error} kind={scope.kind} subject="scope" />}
      <Status>{stopped ? t("handoffs.sharingStopped") : ""}</Status>
    </div>
  );
}

interface DeleteAllProps {
  scope: NoteScope;
  /** The name of the repository. Absent for a person's own notes. */
  repository?: string;
  onDeleted: () => void;
  /** Called when the person may no longer read the list, or when it may have been deleted. Absent where there is none. */
  onLost?: () => void;
  onBusy?: (busy: boolean) => void;
}

/** Deletes every handoff of a repository, or all of a person's own notes, also where notes are turned off. */
export function DeleteAll({ scope, repository, onDeleted, onLost, onBusy }: DeleteAllProps) {
  const { t } = useTranslation();
  const words = noteWords[scope.kind];
  return (
    <Deletion
      kind={scope.kind} subject="scope" label={t("handoffs.purge")} finalLabel={t("handoffs.purgeFinal")} movedText={t(words.purgeChanged)}
      question={({ count }) => t(words.purgeQuestion, { number: count })}
      facts={repository === undefined ? undefined : <RepositoryRow name={repository} />}
      preview={() => previewHandoffsPurge(scope)}
      remove={({ stream, creation_generation }) => purgeHandoffs(scope, { stream, creation_generation })}
      onRemoved={onDeleted} onLost={onLost} onBusy={onBusy}
    />
  );
}
