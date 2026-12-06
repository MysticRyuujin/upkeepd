/// <reference types="vite/client" />

import { describe, expect, it } from "vitest";

// A browser drops an SVG that is not well-formed XML without a console error,
// so a broken tab icon is easy to ship and hard to notice.
const svgs = Object.entries(
  import.meta.glob<string>("../public/*.svg", {
    query: "?raw",
    import: "default",
    eager: true,
  }),
);

describe("public SVG assets", () => {
  it("finds the SVGs", () => {
    expect(svgs.length).toBeGreaterThan(0);
  });

  it.each(svgs)("%s parses as XML", (_path, source) => {
    const doc = new DOMParser().parseFromString(source, "image/svg+xml");
    expect(doc.getElementsByTagName("parsererror")).toHaveLength(0);
    expect(doc.documentElement.localName).toBe("svg");
  });
});
