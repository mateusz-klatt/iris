import type { TFunction } from "i18next";
import { expect, it } from "vitest";

import type { Repository } from "./api";
import { recordChoice } from "./recordName";

const t = ((key: string, values: { host: string }) => `${key} ${values.host}`) as unknown as TFunction;
const repository = (id: string, name: string, more: Partial<Repository> = {}): Repository => ({ id, name, aliases: [], ...more });

it("adds the id only where a name does not tell repositories apart", () => {
  const iris = repository("rp_iris", "iris");
  const one = repository("rp_1", "memories");
  const two = repository("rp_2", "memories");
  const unnamed = repository("rp_3", "");
  const outside = repository("rp_4", "", { kind: "outside", host: "home" });
  const all = [iris, one, two, unnamed, outside];
  expect(all.map((item) => recordChoice(item, all, t))).toEqual([
    "iris",
    "memories · rp_1",
    "memories · rp_2",
    "rp_3",
    "console.outsideGit home",
  ]);
});
