import { useTranslation } from "react-i18next";

import { timeLeft } from "./timeLeft";

// Expiry shows the time left on a claim, "Expired" after it, and a time it cannot read as given.
export function Expiry({ at, now, locale }: { at: string; now: number; locale: string }) {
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
