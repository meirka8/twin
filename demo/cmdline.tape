# The command line: a line of your shell, with path completion.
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
Output docs/demo/cmdline.gif

Hide
Type "source demo/setup.sh && clear"
Enter
Type "twin-fm"
Enter
Sleep 1500ms
Show
Sleep 1s
Type ":"
Sleep 600ms
Type "ls -l do"
Tab
Sleep 1s
Tab
Sleep 1s
Enter
Sleep 2s
Type ":"
Type "cd src"
Sleep 600ms
Enter
Sleep 1500ms
