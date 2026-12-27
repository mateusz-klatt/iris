import { afterEach, describe, expect, it, vi } from "vitest";

import i18n, {
  canonicalLocale,
  englishTranslation,
  formatWhen,
  formatWhenShort,
  loadLocale,
  localeMetadata,
  supportedLocales,
  type SupportedLocale,
  type TranslationResource,
} from "./i18n";

const localeCatalogs = import.meta.glob<{ default: TranslationResource }>(
  "./locales/*.ts",
  { eager: true },
);

const flatten = (
  value: unknown,
  prefix = "",
): Record<string, string> => {
  if (typeof value === "string") {
    return { [prefix]: value };
  }
  if (typeof value !== "object" || value === null || Array.isArray(value)) {
    throw new TypeError(`Invalid translation value at ${prefix || "<root>"}.`);
  }
  return Object.fromEntries(
    Object.entries(value).flatMap(([key, child]) =>
      Object.entries(flatten(child, prefix.length === 0 ? key : `${prefix}.${key}`)),
    ),
  );
};

const placeholders = (value: string) =>
  [...value.matchAll(/{{\s*([A-Za-z0-9_]+)\s*}}/g)]
    .map((match) => match[1])
    .sort();

const pluralCategories = ["zero", "one", "two", "few", "many", "other"];

describe("Iris locale catalog contract", () => {
  afterEach(async () => {
    await loadLocale("en");
  });

  it("keeps translated catalogs out of the initial resource bundle", () => {
    expect(i18n.hasResourceBundle("en", "translation")).toBe(true);
    expect(i18n.hasResourceBundle("pl", "translation")).toBe(false);
  });

  it("has English plus exactly 44 complete translated catalogs", () => {
    expect(supportedLocales).toHaveLength(45);
    expect(new Set(supportedLocales).size).toBe(45);
    expect(Object.keys(localeMetadata).sort()).toEqual([...supportedLocales].sort());
    const translated = supportedLocales.filter((locale) => locale !== "en");
    const expectedPaths = translated.map((locale) => `./locales/${locale}.ts`).sort();
    expect(Object.keys(localeCatalogs).sort()).toEqual(expectedPaths);

    const english = flatten(englishTranslation);
    for (const locale of translated) {
      const module = localeCatalogs[`./locales/${locale}.ts`];
      expect(module, locale).toBeDefined();
      const catalog = flatten(module?.default);
      expect(Object.keys(catalog).sort(), locale).toEqual(Object.keys(english).sort());
      const emptyKeys = Object.entries(catalog)
        .filter(([, value]) => value.trim().length === 0)
        .map(([key]) => key);
      expect(emptyKeys, `${locale}: empty translations`).toEqual([]);
      const placeholderMismatches = Object.entries(catalog)
        .filter(([key, value]) =>
          placeholders(value).join(",") !== placeholders(english[key] ?? "").join(","),
        )
        .map(([key]) => key);
      expect(placeholderMismatches, `${locale}: mismatched placeholders`).toEqual([]);
      for (const category of pluralCategories) {
        const key = `inbox.count_${category}`;
        expect(catalog[key], `${locale}:${key}`).toBeTruthy();
      }
    }
  });

  it("canonicalizes human input without corrupting mixed-case BCP-47 tags", () => {
    expect(canonicalLocale(" MY-mm ")).toBe("my-MM");
    expect(canonicalLocale("zh-hAnT")).toBe("zh-Hant");
    expect(canonicalLocale("PL")).toBe("pl");
    expect(canonicalLocale("not-a-locale")).toBeNull();
  });

  it("fails closed when an unregistered catalog reaches the typed loader boundary", async () => {
    await expect(
      loadLocale("not-a-locale" as SupportedLocale),
    ).rejects.toThrow("No translation catalog is registered for not-a-locale.");
    expect(i18n.resolvedLanguage ?? i18n.language).toBe("en");
  });

  it.each([
    ["ar", "en", "Sign in"],
    ["he", "pl", "Zaloguj się"],
  ] as const)("ignores a delayed %s catalog after switching accounts to %s", async (previous, current, signIn) => {
    const catalog = localeCatalogs[`./locales/${previous}.ts`]!;
    let finishImport!: (module: { default: TranslationResource }) => void;
    const delayedImport = new Promise<{ default: TranslationResource }>((resolve) => {
      finishImport = resolve;
    });
    const importStarted = vi.fn(() => delayedImport);
    vi.doMock(`./locales/${previous}`, importStarted);
    try {
      const priorAccount = loadLocale(previous);
      await vi.waitFor(() => expect(importStarted).toHaveBeenCalledOnce());

      await loadLocale("en");
      expect(i18n.language).toBe("en");
      expect(document.documentElement.lang).toBe("en");
      expect(document.documentElement.dir).toBe("ltr");

      await loadLocale(current);
      finishImport(catalog);
      await priorAccount;
      expect(i18n.language).toBe(current);
      expect(document.documentElement.lang).toBe(current);
      expect(document.documentElement.dir).toBe("ltr");
      expect(i18n.t("accountUi.signIn")).toBe(signIn);
      expect(i18n.hasResourceBundle(previous, "translation")).toBe(true);
    } finally {
      vi.doUnmock(`./locales/${previous}`);
    }
  });

  it("loads every catalog and applies only the three declared RTL directions", async () => {
    const rtlLocales = supportedLocales.filter(
      (locale) => localeMetadata[locale].direction === "rtl",
    );
    expect(rtlLocales).toEqual(["ar", "fa", "he"]);

    for (const locale of supportedLocales) {
      await loadLocale(locale);
      expect(i18n.resolvedLanguage ?? i18n.language).toBe(locale);
      expect(document.documentElement.lang).toBe(locale);
      expect(document.documentElement.dir).toBe(localeMetadata[locale].direction);
      expect(i18n.t("appName")).toBe("Iris");
      const catalog = locale === "en"
        ? englishTranslation
        : localeCatalogs[`./locales/${locale}.ts`]?.default;
      expect(i18n.t("accountUi.signIn")).toBe(catalog?.accountUi.signIn);
    }
  });

  it("formats timestamps in the requested locale, reuses cached formatters, and falls back safely for bad or unknown locales", () => {
    const iso = "2026-11-22T12:23:00Z";
    const secondIso = "2026-11-06T10:05:00Z";
    const options: Intl.DateTimeFormatOptions = { dateStyle: "medium", timeStyle: "short" };
    const OriginalDateTimeFormat = Intl.DateTimeFormat;
    const expectedEn = new OriginalDateTimeFormat("en", options).format(new Date(iso));
    const expectedPl = new OriginalDateTimeFormat("pl", options).format(new Date(iso));
    const expectedFr1 = new OriginalDateTimeFormat("fr", options).format(new Date(iso));
    const expectedFr2 = new OriginalDateTimeFormat("fr", options).format(new Date(secondIso));

    expect(formatWhen(iso, "en")).toBe(expectedEn);
    expect(formatWhen(iso, "pl")).toBe(expectedPl);
    expect(formatWhen(iso, "pl")).toContain("lis");
    expect(formatWhen(iso, "pl")).not.toBe(expectedEn);
    expect(formatWhen("", "pl")).toBe("");
    expect(formatWhen("soon", "pl")).toBe("soon");

    const spy = vi.spyOn(Intl, "DateTimeFormat").mockImplementation(
      function (...args: ConstructorParameters<typeof Intl.DateTimeFormat>) {
        return new OriginalDateTimeFormat(...args);
      } as unknown as typeof Intl.DateTimeFormat,
    );
    try {
      expect(formatWhen(iso, "fr")).toBe(expectedFr1);
      expect(formatWhen(secondIso, "fr")).toBe(expectedFr2);
      expect(formatWhen(iso, " FR ")).toBe(expectedFr1);
      expect(spy).toHaveBeenCalledTimes(1);
      expect(spy).toHaveBeenCalledWith("fr", options);

      // Malformed and valid-but-unknown locale tags fall back safely to the app's default ("en").
      expect(formatWhen(iso, "not_a_valid_locale")).toBe(expectedEn);
      expect(formatWhen(iso, "bad!locale")).toBe(expectedEn);
      expect(formatWhen(iso, "")).toBe(expectedEn);
      expect(formatWhen(iso, "zz")).toBe(expectedEn);
      expect(formatWhen(iso, "tlh")).toBe(expectedEn);
      expect(spy).not.toHaveBeenCalledWith("not_a_valid_locale", expect.anything());
      expect(spy).not.toHaveBeenCalledWith("bad!locale", expect.anything());
      expect(spy).not.toHaveBeenCalledWith("", expect.anything());
      expect(spy).not.toHaveBeenCalledWith("zz", expect.anything());
      expect(spy).not.toHaveBeenCalledWith("tlh", expect.anything());
    } finally {
      spy.mockRestore();
    }
  });

  it("leaves out of a short date what the reader can tell without it", () => {
    const now = new Date(2026, 11, 27, 18, 40);
    const thisMorning = new Date(2026, 11, 27, 9, 5).toISOString();
    const lastNight = new Date(2026, 11, 26, 23, 59).toISOString();
    const lastYear = new Date(2025, 11, 27, 9, 5).toISOString();
    expect(formatWhenShort(thisMorning, "en", now)).toMatch(/^9:05\sAM$/);
    expect(formatWhenShort(thisMorning, "pl", now)).toMatch(/^0?9:05$/);
    expect(formatWhenShort(lastNight, "en", now)).toMatch(/^Dec 26, 11:59\sPM$/);
    expect(formatWhenShort(lastNight, "pl", now)).toBe("26 gru, 23:59");
    expect(formatWhenShort(lastYear, "en", now)).toBe(formatWhen(lastYear, "en"));
    expect(formatWhenShort("", "en", now)).toBe("");
    expect(formatWhenShort("soon", "en", now)).toBe("soon");
  });
});
