module term-relay

go 1.25.0

toolchain go1.26.12

require (
	github.com/charmbracelet/x/ansi v0.11.7
	github.com/charmbracelet/x/vt v0.0.0-20260602025833-85a30b5e440a
	github.com/coder/websocket v1.8.14
	github.com/creack/pty v1.1.24
	go.yaml.in/yaml/v3 v3.0.4
	golang.org/x/sys v0.44.0
)

// Temporary replacement for charmbracelet/x#954. Remove this when the
// upstream margin-bounds fix is available in github.com/charmbracelet/x/vt.
replace github.com/charmbracelet/x/vt => github.com/trentkm/x/vt v0.0.0-20260820002401-ae9d7dca09ce

require (
	github.com/charmbracelet/colorprofile v0.4.2 // indirect
	github.com/charmbracelet/ultraviolet v0.0.0-20260303162955-0b88c25f3fff // indirect
	github.com/charmbracelet/x/exp/ordered v0.1.0 // indirect
	github.com/charmbracelet/x/term v0.2.2 // indirect
	github.com/charmbracelet/x/termios v0.1.1 // indirect
	github.com/charmbracelet/x/windows v0.2.2 // indirect
	github.com/clipperhouse/displaywidth v0.11.0 // indirect
	github.com/clipperhouse/uax29/v2 v2.7.0 // indirect
	github.com/lucasb-eyer/go-colorful v1.4.0 // indirect
	github.com/mattn/go-runewidth v0.0.23 // indirect
	github.com/muesli/cancelreader v0.2.2 // indirect
	github.com/rivo/uniseg v0.4.7 // indirect
	github.com/xo/terminfo v0.0.0-20220910002029-abceb7e1c41e // indirect
	golang.org/x/sync v0.19.0 // indirect
)
