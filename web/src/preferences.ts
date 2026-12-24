import { supportedLocales, type SupportedLocale } from "./i18n";

export function isSupportedLocale(value: unknown): value is SupportedLocale {
  return supportedLocales.some((locale) => locale === value);
}

// Browsers name written Norwegian by its two forms. Iris has one translation for both.
const languageAliases: Readonly<Record<string, string>> = { nb: "no", nn: "no" };

function languageAndScript(tag: string): { language: string; script: string | undefined } {
  const { language, script } = new Intl.Locale(tag).maximize();
  return { language: languageAliases[language] ?? language, script };
}

/** The first of the browser's languages that Iris has. A region counts only for the script it implies. */
export function browserLocale(languages: readonly string[] = globalThis.navigator.languages): SupportedLocale {
  for (const tag of languages) {
    let wanted;
    try {
      wanted = languageAndScript(tag);
    } catch {
      continue; // not a language tag
    }
    const { language, script } = wanted;
    const sameLanguage = supportedLocales.filter((locale) => languageAndScript(locale).language === language);
    const match = sameLanguage.find((locale) => languageAndScript(locale).script === script) ?? sameLanguage[0];
    if (match !== undefined) return match;
  }
  return "en";
}

export const uiLocalePreferenceKey = "iris.uiLocale";

export function clearUiLocale(): void {
  try {
    globalThis.localStorage.removeItem(uiLocalePreferenceKey);
  } catch {
    // Account language is also held only in memory when storage is unavailable.
  }
}

export function readUiLocale(
  storage: Pick<Storage, "getItem"> | undefined = globalThis.localStorage,
): SupportedLocale | null {
  try {
    const value = storage?.getItem(uiLocalePreferenceKey);
    return isSupportedLocale(value) ? value : null;
  } catch {
    return null;
  }
}

export function writeUiLocale(
  locale: SupportedLocale,
  storage: Pick<Storage, "setItem"> | undefined = globalThis.localStorage,
): void {
  try {
    storage?.setItem(uiLocalePreferenceKey, locale);
  } catch {
    // The choice still applies for this visit when storage is blocked.
  }
}
