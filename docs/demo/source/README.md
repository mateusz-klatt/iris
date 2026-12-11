# Iris terminal demo

The source of [`../iris.webp`](../iris.webp), the clip in the main README.

The clip shows two Iris v0.1.19 executions in a synthetic repository. Codex
claims a file. Iris refuses Claude's overlapping claim. Claude sends a
message about test coverage, Codex marks it handled, and Claude sees the
receipt.

`claims.txt` and `mail.txt` are the two screens, with their terminal colours.
`capture.json` holds the values they show. A script, `demo.py`, captured those
values from real Iris MCP calls: it ran an ephemeral loopback hub and two MCP
stdio clients, checked each result, and printed the screens. Commit aad4bcf in
[#652](https://github.com/mateusz-klatt/iris/pull/652) has that script.

The committed clip was recorded from the script, which prints each screen line
by line. The tape shows a screen all at once, so a new recording has the same
text but not the same pacing.

## Render on WSL

Put VHS, ttyd and FFmpeg on PATH. The tape uses DejaVu Sans Mono. VHS launches
its own headless browser profile. [Charm VHS documentation](https://github.com/charmbracelet/vhs/blob/v0.12.1/README.md#installation)

From this directory, run:

```sh
vhs iris.tape
ffmpeg -i iris.gif -c:v libwebp_anim -lossless 1 -compression_level 6 -loop 0 ../iris.webp
```

The GIF is an intermediate that the tape recreates, so Git ignores it. Commit the
WebP.
