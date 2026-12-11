# Iris terminal demo

The source of [`../iris.webp`](../iris.webp), the clip in the main README.

The clip shows two Iris v0.1.19 executions in a synthetic repository. Codex
claims a file. Iris refuses Claude's overlapping claim. Claude sends a
message about test coverage, Codex marks it handled, and Claude sees the
receipt.

`capture.json` contains the fields shown on screen, projected from an
isolated capture. `demo.py` opens an ephemeral loopback hub, uses a temporary
database and token files, and runs two Iris MCP stdio clients. It validates
the results before writing the capture. The recording uses the capture
directly. Rendering requires no running Iris hub or model calls.

## Render on WSL

Put Python 3, VHS, ttyd and FFmpeg on PATH. The tape uses DejaVu Sans Mono.
VHS launches its own headless browser profile. [Charm VHS documentation](https://github.com/charmbracelet/vhs/blob/v0.12.1/README.md#installation)

From the directory containing the tape, script and capture, run:

```sh
vhs iris.tape
ffmpeg -i iris.gif -c:v libwebp_anim -lossless 1 -compression_level 6 -loop 0 ../iris.webp
```

The GIF is an intermediate that the tape recreates, so Git ignores it. Commit the
WebP.

To refresh the capture, put Iris v0.1.19 on PATH and run
`python3 demo.py capture` from an ordinary WSL terminal outside the Codex or
Claude process tree. This lets both MCP shims run without inheriting the
other client's identity. Then rerun the tape.
