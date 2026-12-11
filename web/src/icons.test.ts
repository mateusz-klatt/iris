import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { expect, it } from "vitest";

const read = (path: string) => readFileSync(resolve(import.meta.dirname, "..", path));

// The hub answers a missing file with the console's HTML, so one of these left out would not
// fail: assistants would just show another site's icon beside the connector.
it("ships every icon that a browser or an assistant asks for", () => {
  const links = [...read("index.html").toString().matchAll(/<link rel="icon" href="\/([^"]+)"/g)].map((match) => match[1]);
  expect(links).toEqual(["favicon.ico", "iris-rainbow.svg"]);
  expect([...read("public/favicon.ico").subarray(0, 4)]).toEqual([0, 0, 1, 0]);
  expect(read("public/iris-rainbow.svg").toString()).toMatch(/^<svg/);
  // The MCP server names this one (internal/hub/connector_mcp.go).
  const png = read("public/iris-icon.png");
  expect(png.subarray(1, 4).toString()).toBe("PNG");
  expect([png.readUInt32BE(16), png.readUInt32BE(20)]).toEqual([256, 256]);
});
