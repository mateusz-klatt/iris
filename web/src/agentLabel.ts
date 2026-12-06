/** Plain text beside a hub name. A label is untrusted and is never rendered as Markdown. */
export function withAgentLabel(name: string, label?: string): string {
  if (!label) {
    return name;
  }
  return `${name} · ${label}`;
}
