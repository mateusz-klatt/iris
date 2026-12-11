Output "iris.gif"

Set Shell "bash"
Set FontFamily "DejaVu Sans Mono"
Set FontSize 19
Set Width 1080
Set Height 502
Set Padding 26
Set Framerate 18
Set Theme "Catppuccin Mocha"
Set TypingSpeed 34ms

Hide
Type `unset PROMPT_COMMAND; PS1='iris-demo $ '; clear` Enter
Wait+Line@5s /^iris-demo [$] *$/
Show
Sleep 450ms

Type "cat claims.txt" Enter
Wait+Line@10s /^iris-demo [$] *$/
Sleep 2.4s

Hide
Type "clear" Enter
Wait+Line@5s /^iris-demo [$] *$/
Show
Sleep 350ms

Type "cat mail.txt" Enter
Wait+Line@10s /^iris-demo [$] *$/
Sleep 3.2s
