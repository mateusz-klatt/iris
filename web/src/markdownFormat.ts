export type MarkdownFormat =
  | "heading"
  | "bold"
  | "italic"
  | "inlineCode"
  | "link"
  | "bulletedList"
  | "codeBlock";

export interface FormattedDraft {
  value: string;
  selectionStart: number;
  selectionEnd: number;
}

function wrap(value: string, start: number, end: number, before: string, after: string): FormattedDraft {
  const selected = value.slice(start, end);
  return {
    value: `${value.slice(0, start)}${before}${selected}${after}${value.slice(end)}`,
    selectionStart: start + before.length,
    selectionEnd: end + before.length,
  };
}

/**
 * Inserts Markdown syntax around the current selection or caret without rendering or interpreting
 * anything beyond plain text in the draft.
 */
export function applyMarkdownFormat(
  value: string,
  start: number,
  end: number,
  format: MarkdownFormat,
): FormattedDraft {
  switch (format) {
    case "bold":
      return wrap(value, start, end, "**", "**");
    case "italic":
      return wrap(value, start, end, "*", "*");
    case "inlineCode":
      return wrap(value, start, end, "`", "`");
    case "link": {
      const selected = value.slice(start, end);
      const next = `${value.slice(0, start)}[${selected}]()${value.slice(end)}`;
      const caret = selected.length > 0 ? start + selected.length + 3 : start + 1;
      return { value: next, selectionStart: caret, selectionEnd: caret };
    }
    case "heading": {
      const lineStart = start === 0 ? 0 : value.lastIndexOf("\n", start - 1) + 1;
      const prefix = "## ";
      return {
        value: `${value.slice(0, lineStart)}${prefix}${value.slice(lineStart)}`,
        selectionStart: start + prefix.length,
        selectionEnd: end + prefix.length,
      };
    }
    case "bulletedList": {
      const lineStart = start === 0 ? 0 : value.lastIndexOf("\n", start - 1) + 1;
      const segment = value.slice(lineStart, end);
      const prefixed = segment
        .split("\n")
        .map((line) => `- ${line}`)
        .join("\n");
      return {
        value: `${value.slice(0, lineStart)}${prefixed}${value.slice(end)}`,
        selectionStart: start + 2,
        selectionEnd: end + prefixed.length - segment.length,
      };
    }
    case "codeBlock": {
      const before = value.slice(0, start);
      const selected = value.slice(start, end);
      const after = value.slice(end);
      const lead = before.length > 0 && !before.endsWith("\n") ? "\n" : "";
      const trail = after.length > 0 && !after.startsWith("\n") ? "\n" : "";
      const open = `${lead}\`\`\`\n`;
      const close = `\n\`\`\`${trail}`;
      const selectionStart = before.length + open.length;
      return {
        value: `${before}${open}${selected}${close}${after}`,
        selectionStart,
        selectionEnd: selectionStart + selected.length,
      };
    }
  }
}
