package twin

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

// Which terminal emulator a Session (twin-gui) runs programs in, and how it is told to run
// one. The command Twin wants run is added after the emulator's own arguments, as arguments
// of their own, never through a shell. The first of these that is there:
//
//   - [gui] terminal of the config: a program and its arguments, split as $VISUAL is
//     (splitCommand). It has no placeholder. It is the user's word, so one that is not
//     installed is an error, not a reason to look further.
//   - $TERMINAL, read the same way; one that cannot be used is passed over.
//   - xdg-terminal-exec, the desktop's own choice where there is one, and
//     x-terminal-emulator, Debian's.
//   - The first of knownTerminals.
//
// A setting or a $TERMINAL whose program is one of knownTerminals, by its base name, gets the
// argument that one takes a command after ("kitty", "xterm -fa Mono"), unless it ends with
// such an argument already (runArgs). An unknown $TERMINAL of one word gets "-e", what most
// take; with arguments, and as a setting in any case, an unknown one is used as it is
// written. An emulator whose "-e" takes a single string needs the setting.
//
// Programs are found by absoluteLookPath: never in the folder a pane shows.

// guiConfig is the [gui] section: what only twin-gui does. twin-fm reads the same file and
// uses none of it. The font settings are checked in window_look.go.
type guiConfig struct {
	// Terminal is the terminal emulator programs run in, with the arguments after which it
	// takes the command to run: "kitty --", "alacritty -e". nil looks for one.
	Terminal *string `toml:"terminal"`
	// Font is the family the window draws text in, a string; FontSize its size in points,
	// a number from fontSizeMin to fontSizeMax; FallbackFonts the families tried, in their
	// order, for a character the font lacks, a list of strings. Each is nil for the
	// window's own. They are read as written, so that a wrong type is said in Twin's
	// words; check parses them into font, fontSize and fallback.
	Font          any `toml:"font"`
	FontSize      any `toml:"font_size"`
	FallbackFonts any `toml:"fallback_fonts"`
	// Bidi has the window put right-to-left text into the order it is read in: false draws
	// every character where the frame has it, Hebrew and Arabic from the left. nil is
	// true. See bidi.go.
	Bidi *bool `toml:"bidi"`

	font     string   // Font, "" for none
	fontSize float64  // FontSize in points, 0 for none
	fallback []string // FallbackFonts
}

// check reports the [gui] settings Twin cannot use, each of them, and parses the font's.
func (c *guiConfig) check() error {
	var errs []error
	if c.Terminal != nil {
		if _, err := splitTerminal(*c.Terminal); err != nil {
			errs = append(errs, fmt.Errorf("gui.terminal: %w", err))
		}
	}
	errs = append(errs, c.checkFont())
	return errors.Join(errs...)
}

// splitTerminal reads a terminal emulator and its arguments.
func splitTerminal(s string) ([]string, error) {
	if strings.TrimSpace(s) == "" {
		return nil, errors.New("it is blank; leave it out for the terminal Twin finds")
	}
	if strings.ContainsRune(s, 0) {
		return nil, fmt.Errorf("%q holds a NUL byte", s)
	}
	argv, err := splitCommand(s)
	if err != nil {
		return nil, err
	}
	if strings.ContainsRune(argv[0], '/') && !filepath.IsAbs(argv[0]) {
		return nil, fmt.Errorf("%q is a relative path; write an absolute path or a name found in PATH", argv[0])
	}
	return argv, nil
}

// knownTerminal is a terminal emulator and the arguments after which it runs a command.
type knownTerminal struct {
	name string
	args []string
}

// knownTerminals are tried in this order. The arguments of kitty (0.51), ghostty (1.4),
// alacritty (0.17), wezterm (20240203), gnome-terminal (3.60) and kgx (51) are from their
// manual, --help or desktop entry; the others' are not verified here. cosmic-term's help
// does not mention -e.
var knownTerminals = []knownTerminal{
	{"ghostty", []string{"-e"}},
	{"kitty", []string{"--"}},
	{"wezterm", []string{"start", "--"}},
	{"alacritty", []string{"-e"}},
	{"foot", nil},
	{"konsole", []string{"-e"}},
	{"gnome-terminal", []string{"--"}},
	{"ptyxis", []string{"--"}},
	{"kgx", []string{"--"}},
	{"xfce4-terminal", []string{"-x"}},
	{"xterm", []string{"-e"}},
	{"cosmic-term", []string{"-e"}},
}

// systemTerminals are the programs that start the terminal the system is set to use.
var systemTerminals = []knownTerminal{
	{"xdg-terminal-exec", nil},
	{"x-terminal-emulator", []string{"-e"}},
}

// errNoTerminal is no terminal emulator found.
var errNoTerminal = errors.New("no terminal emulator was found to run it in; name yours in the config, as [gui] terminal = \"kitty --\"")

// terminalCommand is the emulator to start, its program as an absolute path, and the
// arguments the command to run goes after: see the top of the file.
func terminalCommand(c guiConfig, getenv func(string) string, look func(string) (string, error)) ([]string, error) {
	if c.Terminal != nil {
		argv, err := splitTerminal(*c.Terminal)
		if err != nil {
			return nil, fmt.Errorf("[gui] terminal: %w", err)
		}
		argv, _ = withRunArgs(argv)
		path, err := look(argv[0])
		if err != nil {
			return nil, fmt.Errorf("[gui] terminal: %w", err)
		}
		return append([]string{path}, argv[1:]...), nil
	}
	if env := getenv("TERMINAL"); strings.TrimSpace(env) != "" {
		if argv, err := splitTerminal(env); err == nil {
			argv, known := withRunArgs(argv)
			if !known && len(argv) == 1 {
				argv = append(argv, "-e")
			}
			if path, err := look(argv[0]); err == nil {
				return append([]string{path}, argv[1:]...), nil
			}
		}
	}
	for _, t := range slices.Concat(systemTerminals, knownTerminals) {
		if path, err := look(t.name); err == nil {
			return append([]string{path}, t.args...), nil
		}
	}
	return nil, errNoTerminal
}

// runArgs are the arguments after which one terminal or another takes a command: argv that
// ends with one says all it has to.
var runArgs = []string{"--", "-e", "-x"}

// withRunArgs adds to argv what its terminal takes a command after, if it is a known one and
// argv does not end with such an argument already; known says that it is. A subcommand
// ("wezterm start") that argv has is not added again.
func withRunArgs(argv []string) (with []string, known bool) {
	all := slices.Concat(systemTerminals, knownTerminals)
	i := slices.IndexFunc(all, func(t knownTerminal) bool { return t.name == filepath.Base(argv[0]) })
	if i < 0 {
		return argv, false
	}
	if len(argv) > 1 && slices.Contains(runArgs, argv[len(argv)-1]) {
		return argv, true
	}
	args := all[i].args
	for len(args) > 1 && slices.Contains(argv[1:], args[0]) {
		args = args[1:]
	}
	return append(slices.Clone(argv), args...), true
}
