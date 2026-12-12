import type { ReactNode } from "react";
import { useTranslation } from "react-i18next";

// A slot marker that no translation or name contains: the sentence is split on it.
const slot = "\u0000";

// Isolated renders a translated sentence with each value in its own <bdi>. A value such as an
// assistant's registered name or a person's display name was chosen by someone else, and a
// direction control in it would otherwise reorder the words around it.
export function Isolated({ text, values }: { text: (slots: Record<string, string>) => string; values: Record<string, ReactNode> }) {
  const slots = Object.fromEntries(Object.keys(values).map((name) => [name, slot + name + slot]));
  // The parts alternate: text, slot name, text, and so on.
  return <>{text(slots).split(slot).map((part, index) => index % 2 === 1 ? <bdi key={index}>{values[part]}</bdi> : part)}</>;
}

// SharedAuthor is "person via sender", with the correspondence language when the author set one.
export function SharedAuthor({ person, sender, locale }: { person: string | undefined; sender: string; locale: string | undefined }) {
  const { t } = useTranslation();
  return <>
    <Isolated values={{ person, sender }} text={(slots) => t("accountUi.sharedAuthor", slots)} />
    {locale ? t("accountUi.correspondenceLabel", { locale }) : null}
  </>;
}
