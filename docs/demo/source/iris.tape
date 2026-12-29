Output "iris.gif"

Set Shell "bash"
Set FontFamily "Consolas, DejaVu Sans Mono, monospace"
Set FontSize 19
Set Width 1000
Set Height 474
Set Padding 24
Set Framerate 16
Set Theme "Catppuccin Mocha"
Set TypingSpeed 18ms

Hide
Type `unset PROMPT_COMMAND; PS1='iris-demo $ '; clear` Enter
Wait+Line@5s /^iris-demo [$] *$/
Show
Sleep 350ms
Type "cat files.txt" Enter
Wait+Line@10s /^iris-demo [$] *$/
Sleep 3.2s

Hide
Type "clear" Enter
Wait+Line@5s /^iris-demo [$] *$/
Show
Sleep 250ms
Type "cat mail.txt" Enter
Wait+Line@10s /^iris-demo [$] *$/
Sleep 4.2s

Hide
Type "clear" Enter
Wait+Line@5s /^iris-demo [$] *$/
Show
Sleep 250ms
Type "cat runner.txt" Enter
Wait+Line@10s /^iris-demo [$] *$/
Sleep 4.2s
