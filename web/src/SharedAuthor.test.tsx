import { render } from "@testing-library/react";
import { describe, expect, it } from "vitest";

import { loadLocale } from "./i18n";
import { Isolated, SharedAuthor } from "./SharedAuthor";

// A right-to-left override, made from its code point so that this file holds none.
const override = String.fromCodePoint(0x202e);

describe("SharedAuthor", () => {
  it("isolates each name, so a direction control in one cannot reorder the sentence", () => {
    const { container } = render(<p><SharedAuthor person={"Anna" + override} sender={"Claude" + override} locale={undefined} /></p>);
    const names = container.querySelectorAll("p > bdi");
    expect(Array.from(names, (name) => name.textContent)).toEqual(["Anna" + override, "Claude" + override]);
    expect(container.textContent).toBe(`Anna${override} via Claude${override}`);
  });

  it("follows the translation's word order and adds the correspondence language", async () => {
    await loadLocale("tr");
    try {
      const { container } = render(<p><SharedAuthor person="Anna" sender="Claude" locale="pl" /></p>);
      expect(Array.from(container.querySelectorAll("bdi"), (name) => name.textContent)).toEqual(["Claude", "Anna"]);
      expect(container.textContent).toBe("Claude aracılığıyla Anna (pl)");
    } finally {
      await loadLocale("en");
    }
  });

  it("keeps a sentence without slots as it is", () => {
    const { container } = render(<p><Isolated values={{ name: "x" }} text={() => "no names"} /></p>);
    expect(container.innerHTML).toBe("<p>no names</p>");
  });
});
