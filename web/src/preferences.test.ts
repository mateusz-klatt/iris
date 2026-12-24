import { describe, expect, it } from "vitest";

import { browserLocale, readUiLocale, uiLocalePreferenceKey, writeUiLocale } from "./preferences";

function memoryStorage(initial: Record<string, string> = {}) {
  const values = new Map(Object.entries(initial));
  return {
    getItem: (key: string) => values.get(key) ?? null,
    setItem: (key: string, value: string) => {
      values.set(key, value);
    },
    read: (key: string) => values.get(key) ?? null,
  };
}

describe("interface language preference", () => {
  it("stores only a supported locale on this computer", () => {
    const storage = memoryStorage();
    expect(readUiLocale(storage)).toBeNull();
    writeUiLocale("pl", storage);
    expect(storage.read(uiLocalePreferenceKey)).toBe("pl");
    expect(readUiLocale(storage)).toBe("pl");
    expect(readUiLocale(memoryStorage({ [uiLocalePreferenceKey]: "nope" }))).toBeNull();
  });

  it("ignores storage that refuses access", () => {
    const storage = {
      getItem: () => {
        throw new Error("storage disabled");
      },
      setItem: () => {
        throw new Error("storage disabled");
      },
    };
    expect(readUiLocale(storage)).toBeNull();
    expect(() => writeUiLocale("de", storage)).not.toThrow();
  });
});

describe("the browser's language", () => {
  it.each([
    [["pl-PL", "pl", "en-US"], "pl"],
    [["pt-BR"], "pt"],
    [["zh-TW"], "zh-Hant"],
    [["zh-HK"], "zh-Hant"],
    [["zh-Hant-CN"], "zh-Hant"],
    [["zh-CN"], "zh"],
    [["zh"], "zh"],
    [["nb-NO"], "no"],
    [["nn"], "no"],
    [["my"], "my-MM"],
    [["tl"], "fil"],
    [["iw-IL"], "he"],
    [["sr-Latn-RS"], "sr"],
    [["en-GB", "pl"], "en"],
    [["mt-MT", "it-IT"], "it"],
    [["not a tag", "de-AT"], "de"],
    [["mt"], "en"],
    [[], "en"],
  ])("%j starts Iris in %s", (languages, locale) => {
    expect(browserLocale(languages)).toBe(locale);
  });
});
