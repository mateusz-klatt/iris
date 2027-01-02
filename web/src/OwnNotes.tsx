import { useEffect, useState } from "react";

import { NotesPanel, StoredHandoffs } from "./HandoffsPanel";
import { previewHandoffsPurge, type NoteScope } from "./notesApi";

const own: NoteScope = { kind: "preferences" };

function ServedNotes() {
  // Only this panel knows which note is open. An address would leave it in the browser's history.
  const [noteId, setNoteId] = useState<string>();
  return <NotesPanel scope={own} canManage noteId={noteId} onShow={setNoteId} />;
}

/** What a hub without notes still has of them. Nothing is shown unless there may be something to delete. */
function LeftNotes() {
  const [left, setLeft] = useState(false);
  useEffect(() => {
    void previewHandoffsPurge(own).then(({ count }) => count > 0, () => true).then(setLeft);
  }, []);
  return left ? <div className="panel handoffs-panel"><StoredHandoffs scope={own} /></div> : null;
}

interface Props {
  /** Whether the hub serves notes. An older hub does not say, and has none. */
  served: boolean | undefined;
}

/** The signed-in person's own notes (ADR 057). Nobody else can read them in the console. */
export default function OwnNotes({ served }: Props) {
  return served === undefined ? null : served ? <ServedNotes /> : <LeftNotes />;
}
