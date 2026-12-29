#!/usr/bin/env python3
"""Replay public observations from the local Iris demo capture."""

from contextlib import redirect_stdout
from io import StringIO
import json
from pathlib import Path


COLORS = {"muted": 250, "ink": 255, "violet": 183, "cyan": 117, "mint": 151, "rose": 211}
CAPTURE = Path(__file__).with_name("capture.json")


def paint(text, color, bold=False):
    style = "1;" if bold else ""
    return f"\033[{style}38;5;{COLORS[color]}m{text}\033[0m"


def action(role, request, outcome, details, color="mint"):
    label = paint(role, "violet" if role == "codex-a" else "cyan", True)
    print(f"  {label}   {paint(request, 'ink')}")
    result = paint(outcome, color, True)
    print(f"            {result}  {paint(details, 'ink')}\n")


def replay(scene):
    data = json.loads(CAPTURE.read_text(encoding="utf-8"))
    title = {
        "files": "Claim a file before editing",
        "mail": "Follow a message through delivery and receipt",
        "runner": "Share a build runner",
    }[scene]
    print(f"\n  {paint('IRIS', 'violet', True)}   {paint(data['repo'], 'muted')}")
    print(f"  {paint(title, 'ink', True)}\n")

    if scene == "files":
        file = data["file"]
        request = f'claim(kind="exact", path="{file["path"]}")'
        action("codex-a", request, "Granted", f'Exact claim, fence {file["fence"]}')
        action("codex-b", request, file["refusal"].title(),
               f'{file["holder"]} already holds the claim', "rose")
    elif scene == "mail":
        mail = data["mail"]
        action("codex-b", f'send(subject="{mail["subject"]}")', "Queued",
               f'{mail["deliveries"]} delivery to codex-a')
        action("codex-a", "inbox()", "Message", mail["body"], "cyan")
        action("codex-a", "ack(handled=true)", "Acknowledged", "Marked handled")
        action("codex-b", "receipts()", "Receipt", mail["receipt"].title())
    else:
        runner = data["runner"]
        request = f'claim(resource="{runner["name"]}")'
        action("codex-a", f'claim(resource="{runner["name"]}", new=true)', "Reserved",
               f'Fence {runner["fence_before"]}')
        action("codex-b", request, runner["refusal"].title(), "Runner is reserved by codex-a", "rose")
        action("codex-a", f'release(fence={runner["fence_before"]})', "Released", runner["name"])
        action("codex-b", request, "Reserved", f'Fence {runner["fence_after"]}')


if __name__ == "__main__":
    for scene in ("files", "mail", "runner"):
        output = StringIO()
        with redirect_stdout(output):
            replay(scene)
        CAPTURE.with_name(f"{scene}.txt").write_text(output.getvalue(), encoding="utf-8", newline="\n")
