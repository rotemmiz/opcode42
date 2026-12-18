# 00-splash.tape — true splash/home screen.
# Opens the native splash without selecting the seeded session.
#
# Scenes captured:
#   00-splash   — opcode42 wordmark + empty composer (Tier 0 bg proof: fully painted)
Output out/_00.gif
Set Shell "bash"
Set FontSize 14
Set Width 1600
Set Height 1000
Set Padding 8

Hide
Type `./bin/opcode-tui --no-anim --no-discover --url "$OPCODE_CAPTURE_URL" --dir "$HARNESS_DIR/fixture" --theme "$OPCODE_THEME"`
Enter
Sleep 4s
Show
Sleep 1s

# True splash: opcode42 wordmark + empty composer + fully painted background
Screenshot out/00-splash.png
