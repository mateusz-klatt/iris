# Iris terminal demo

The [clip](../iris.webp) shows two Codex sessions coordinating in a sample repository. One holds
a file claim. The other sends a message and sees when it is marked handled. The sessions then take
turns reserving a shared build runner.

`capture.json` contains the observations used in the clip, and the three `.txt` files are its
screens, with their terminal colours. Two scripts made them: `capture.py` ran a disposable loopback
hub with two local Iris MCP clients and checked the file conflict, the message, its receipt and the
runner handoff; `replay.py` wrote the screens. Commit 102f2281 in
[#1030](https://github.com/mateusz-klatt/iris/pull/1030) has both, with Python 3.10 or later:
`python capture.py --iris <executable>`, then `python replay.py`.

The capture used the official signed Windows amd64 binary of Iris 1.9.3. Session labels, the
repository and the message are synthetic.

To render, put VHS 0.12.1, ttyd, FFmpeg, and Bash on PATH. Use Git Bash on Windows. The
tape uses Consolas or DejaVu Sans Mono. Run these commands from this directory.

```sh
vhs iris.tape
ffmpeg -i iris.gif -c:v libwebp_anim -lossless 1 -compression_level 6 -loop 0 ../iris.webp
```

The GIF is an intermediate. The main README embeds the WebP.
