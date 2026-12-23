import { useState } from "react";
import { useTranslation } from "react-i18next";

import "./account.css";

/** One value of a description list, with a button that copies it. */
export default function CopyValue({ id, label, value }: { id: string; label: string; value: string }) {
  const { t } = useTranslation();
  const [status, setStatus] = useState("");

  const copy = async () => {
    // Emptied first, so that a screen reader hears about a second copy too.
    setStatus("");
    try {
      await navigator.clipboard.writeText(value);
      setStatus("ownAssistants.copied");
    } catch {
      setStatus("ownAssistants.copyFailed");
    }
  };

  return <div>
    <dt id={`${id}-label`}>{label}</dt>
    <dd className="iris-copy">
      <code dir="ltr">{value}</code>
      <button type="button" className="secondary-button" id={`${id}-copy`} aria-labelledby={`${id}-copy ${id}-label`} onClick={() => void copy()}>{t("ownAssistants.copy")}</button>
      <p className="form-status" data-state={status === "ownAssistants.copyFailed" ? "error" : undefined} role="status">{status === "" ? "" : t(status)}</p>
    </dd>
  </div>;
}
