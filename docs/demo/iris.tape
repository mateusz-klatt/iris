Output docs/demo/iris.gif

Require iris
Require python3

Set Shell "bash"
Set FontFamily "Menlo"
Set FontSize 20
Set Width 1180
Set Height 590
Set WindowBar Rings
Set BorderRadius 12
Set Margin 16
Set MarginFill "#161B32"
Set Padding 22
Set Framerate 24
Set TypingSpeed 28ms
Set CursorBlink false
Set Theme { "name": "Iris Night", "black": "#27324A", "red": "#FF8BA7", "green": "#83E2AB", "yellow": "#FFD480", "blue": "#8CB4FF", "magenta": "#C6A7FF", "cyan": "#9DE7F5", "white": "#EDF3FC", "brightBlack": "#8A9AB8", "brightRed": "#FFABC0", "brightGreen": "#B1F7CA", "brightYellow": "#FFE0A0", "brightBlue": "#AAC8FF", "brightMagenta": "#D2BAFF", "brightCyan": "#B7F0FA", "brightWhite": "#FFFFFF", "background": "#0B1122", "foreground": "#E1E9F7", "selection": "#32446A", "cursor": "#D2BAFF" }

Hide
Type "unset PROMPT_COMMAND; PS1='$ '; clear"
Enter
Wait+Line@5s /^\$ *$/
Show
Type "iris version"
Enter
Wait+Line@5s /^\$ *$/
Sleep 1.7s
Type "python3 docs/demo/rehearse.py"
Enter
Wait+Screen@18s /HANDOFF COMPLETE/
Sleep 3.2s
