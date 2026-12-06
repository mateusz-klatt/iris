import { describe, expect, it } from "vitest";

import { applyMarkdownFormat } from "./markdownFormat";

describe("applyMarkdownFormat", () => {
  it("wraps selections and places caret inside empty markers for inline formats", () => {
    expect(applyMarkdownFormat("hello world", 6, 11, "bold")).toEqual({
      value: "hello **world**",
      selectionStart: 8,
      selectionEnd: 13,
    });
    expect(applyMarkdownFormat("hello ", 6, 6, "bold")).toEqual({
      value: "hello ****",
      selectionStart: 8,
      selectionEnd: 8,
    });
    expect(applyMarkdownFormat("note", 0, 4, "italic")).toEqual({
      value: "*note*",
      selectionStart: 1,
      selectionEnd: 5,
    });
    expect(applyMarkdownFormat("run ls", 4, 6, "inlineCode")).toEqual({
      value: "run `ls`",
      selectionStart: 5,
      selectionEnd: 7,
    });
  });

  it("inserts link syntax at caret or around a label, keeping focus in the url or label", () => {
    expect(applyMarkdownFormat("see docs", 4, 8, "link")).toEqual({
      value: "see [docs]()",
      selectionStart: 11,
      selectionEnd: 11,
    });
    expect(applyMarkdownFormat("see ", 4, 4, "link")).toEqual({
      value: "see []()",
      selectionStart: 5,
      selectionEnd: 5,
    });
  });

  it("prefixes lines for headings and bulleted lists", () => {
    expect(applyMarkdownFormat("", 0, 0, "heading")).toEqual({
      value: "## ",
      selectionStart: 3,
      selectionEnd: 3,
    });
    expect(applyMarkdownFormat("Title", 2, 2, "heading")).toEqual({
      value: "## Title",
      selectionStart: 5,
      selectionEnd: 5,
    });
    expect(applyMarkdownFormat("intro\nTitle", 8, 11, "heading")).toEqual({
      value: "intro\n## Title",
      selectionStart: 11,
      selectionEnd: 14,
    });
    expect(applyMarkdownFormat("one\ntwo", 0, 7, "bulletedList")).toEqual({
      value: "- one\n- two",
      selectionStart: 2,
      selectionEnd: 11,
    });
    expect(applyMarkdownFormat("intro\nitem", 6, 10, "bulletedList")).toEqual({
      value: "intro\n- item",
      selectionStart: 8,
      selectionEnd: 12,
    });
  });

  it("fences code blocks cleanly at start, middle, and existing line breaks", () => {
    expect(applyMarkdownFormat("", 0, 0, "codeBlock")).toEqual({
      value: "```\n\n```",
      selectionStart: 4,
      selectionEnd: 4,
    });
    expect(applyMarkdownFormat("before code after", 7, 11, "codeBlock")).toEqual({
      value: "before \n```\ncode\n```\n after",
      selectionStart: 12,
      selectionEnd: 16,
    });
    expect(applyMarkdownFormat("before\ncode\nafter", 7, 11, "codeBlock")).toEqual({
      value: "before\n```\ncode\n```\nafter",
      selectionStart: 11,
      selectionEnd: 15,
    });
  });
});
