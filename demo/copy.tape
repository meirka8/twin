# Copy to the other pane, with the conflict dialog.
Set Shell "bash"
Set FontFamily "JetBrainsMono Nerd Font"
Set FontSize 14
Set Width 1200
Set Height 700
Set Padding 12
Set Theme "Catppuccin Mocha"
Set TypingSpeed 80ms
Set Framerate 15
Set PlaybackSpeed 1
Output docs/demo/copy.gif

Hide
Type "source demo/setup.sh && clear"
Enter
Type "twin-fm"
Enter
Sleep 1500ms
Show
Sleep 1s
Type "notes"
Escape
Insert
Type "report"
Escape
Insert
Sleep 800ms
Alt+c
Sleep 2500ms
Type "r"
Sleep 1500ms
Enter
Sleep 2500ms
