# Iris terminal demo

The [clip](../iris.webp) shows two Codex sessions coordinating in a sample repository. One holds
a file claim. The other sends a message and sees when it is marked handled. The sessions then take
turns reserving a shared build runner.

`capture.py` creates a disposable loopback hub and two local Iris MCP clients. It checks the file
conflict, the message and its sender receipt, and the runner handoff. `capture.json` contains the
observations used in the clip. This fixture was recorded with Iris 1.9.3 from commit
`09280714bd8e296bf02d30464a1a073febf9bab8` using the official signed Windows amd64 binary.
Session labels, the repository, and the message are synthetic. `replay.py` writes three ANSI
screens from the capture. The tape displays those files.

To recapture, use Git and Python 3.10 or later, then run `python capture.py --iris <executable>`
and `python replay.py` from this directory. Use an Iris build that supports named resources.

To render, put VHS 0.12.1, ttyd, FFmpeg, and Bash on PATH. Use Git Bash on Windows. The
tape uses Consolas or DejaVu Sans Mono. Run these commands from this directory.

```sh
vhs iris.tape
ffmpeg -i iris.gif -c:v libwebp_anim -lossless 1 -compression_level 6 -loop 0 ../iris.webp
```

The GIF is an intermediate. The main README embeds the WebP.
