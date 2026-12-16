package main

import (
	"fmt"
	"image/color"
	"io/fs"
	"strconv"
	"strings"

	"charm.land/lipgloss/v2"
)

// LS_COLORS, the colours GNU ls gives files, as dircolors writes them: entries split by
// ":", each a key and the SGR parameters of its style ("di=01;34"). A key is a file type
// in two letters or a "*" followed by the end of a name ("*.tar", "*README"). With
// [theme] ls_colors on, a name takes its LS_COLORS style rather than its kind's colour in
// the theme (see styles.entry). A file whose type and name LS_COLORS says nothing about
// keeps the theme's colour, where ls would use its built-in default (di=01;34, ln=01;36...):
// an LS_COLORS of a few suffixes then colours those and leaves the rest to the theme.
//
// The variable is the user's environment, not Twin's config, so an entry Twin cannot read
// is skipped without a word, as ls does.

// lsColors are the styles parsed from LS_COLORS.
type lsColors struct {
	types map[string]lipgloss.Style // By two-letter key: "di", "ln", "ex"...
	// linkTarget: ln=target, a link takes the style of what it points to.
	linkTarget bool
	// suffixes are the "*suffix" entries that count, newest first: the first that
	// matches a name wins, as in ls (see resolveSuffixes).
	suffixes []lsSuffix
}

// lsSuffix is a "*suffix=sgr" entry: a name ending in suffix takes style.
type lsSuffix struct {
	suffix string
	lower  string // suffix in ASCII lower case, for a match in any case
	exact  bool   // Matches in suffix's own case only
	sgr    string // As written, to tell two entries' styles apart
	style  lipgloss.Style
}

// lsTypes are the two-letter keys Twin reads. ls knows a few more, which Twin skips: rs,
// lc, rc, ec and cl are its own escapes, no is text that is not a name, mi the missing
// target of a broken link in ls -l (Twin draws no targets), ca capabilities, mh hard links
// and do doors, which a pane does not know about.
var lsTypes = map[string]bool{
	"fi": true, "di": true, "ln": true, "or": true,
	"pi": true, "so": true, "bd": true, "cd": true,
	"su": true, "sg": true, "tw": true, "ow": true, "st": true, "ex": true,
}

// lsFallThrough are the types that, uncoloured ("", "0" or "00"), are not set at all: as
// in ls, the file then takes the next rule (su, sg and ex the suffix and then fi; tw, ow
// and st di; or ln). Other types and suffixes keep an uncoloured style: the terminal's text.
var lsFallThrough = map[string]bool{"su": true, "sg": true, "ex": true, "tw": true, "ow": true, "st": true, "or": true}

// parseLSColors reads the value of LS_COLORS. It returns nil when there is nothing in it
// to use.
func parseLSColors(s string) *lsColors {
	ls := &lsColors{types: make(map[string]lipgloss.Style)}
	var suffixes []lsSuffix
	for entry := range strings.SplitSeq(s, ":") {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			continue
		}
		if key == "ln" && value == "target" {
			ls.linkTarget = true
			continue
		}
		style, err := parseSGR(value)
		if err != nil {
			continue
		}
		if suffix, ok := strings.CutPrefix(key, "*"); ok {
			if suffix != "" {
				suffixes = append(suffixes, lsSuffix{suffix: suffix, lower: asciiLower(suffix), sgr: value, style: style})
			}
		} else if lsFallThrough[key] && (value == "" || value == "0" || value == "00") {
			delete(ls.types, key)
		} else if lsTypes[key] {
			ls.types[key] = style
		}
	}
	ls.suffixes = resolveSuffixes(suffixes)
	if len(ls.types) == 0 && len(ls.suffixes) == 0 && !ls.linkTarget {
		return nil
	}
	return ls
}

// resolveSuffixes returns the suffix entries, given in the order of the variable, newest
// first, with their case decided as GNU ls (9.x) decides it: of two entries for the same
// suffix, or for suffixes that differ only by case with the same style, the older one is
// dropped; two that differ only by case and have different styles both match in their own
// case only; every other entry matches in any case.
func resolveSuffixes(in []lsSuffix) []lsSuffix {
	newest := make([]lsSuffix, 0, len(in))
	for i := len(in) - 1; i >= 0; i-- {
		newest = append(newest, in[i])
	}
	groups := make(map[string][]int) // By lower-case suffix: indices into newest, newest first
	for i, e := range newest {
		groups[e.lower] = append(groups[e.lower], i)
	}
	dropped := make([]bool, len(newest))
	for _, group := range groups {
		for a, i := range group {
			if dropped[i] {
				continue
			}
			caseIgnored := false
			for _, j := range group[a+1:] {
				switch {
				case dropped[j]:
				case newest[i].suffix == newest[j].suffix:
					dropped[j] = true
				case newest[i].sgr == newest[j].sgr:
					dropped[j], caseIgnored = true, true
				default:
					newest[i].exact, newest[j].exact = true, true
				}
			}
			if caseIgnored {
				newest[i].exact = false
			}
		}
	}
	out := newest[:0]
	for i, e := range newest {
		if !dropped[i] {
			out = append(out, e)
		}
	}
	return out
}

// asciiLower is s with its ASCII letters in lower case, as ls compares suffixes: other
// letters are compared as they are.
func asciiLower(s string) string {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c >= 'A' && c <= 'Z' {
			b := []byte(s)
			for j := i; j < len(b); j++ {
				if b[j] >= 'A' && b[j] <= 'Z' {
					b[j] += 'a' - 'A'
				}
			}
			return string(b)
		}
	}
	return s
}

// parseSGR turns SGR parameters, as in "01;38;5;208", into a style. An empty value or 0
// is no style at all: the terminal's own text. Parameters with no meaning for a name
// (blink, conceal, fonts...) are left out; one that is not a number, or a colour cut
// short, is an error.
func parseSGR(s string) (lipgloss.Style, error) {
	st := lipgloss.NewStyle()
	if s == "" {
		return st, nil
	}
	var params []int
	for p := range strings.SplitSeq(s, ";") {
		if p == "" {
			params = append(params, 0) // "01;;34", as a terminal reads it
			continue
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return st, fmt.Errorf("%q is not an SGR parameter", p)
		}
		params = append(params, n)
	}
	for i := 0; i < len(params); i++ {
		switch n := params[i]; {
		case n == 0:
			st = lipgloss.NewStyle()
		case n == 1:
			st = st.Bold(true)
		case n == 2:
			st = st.Faint(true)
		case n == 3:
			st = st.Italic(true)
		case n == 4:
			st = st.Underline(true)
		case n == 7:
			st = st.Reverse(true)
		case n == 9:
			st = st.Strikethrough(true)
		case n == 22:
			st = st.Bold(false).Faint(false)
		case n == 23:
			st = st.Italic(false)
		case n == 24:
			st = st.Underline(false)
		case n == 27:
			st = st.Reverse(false)
		case n == 29:
			st = st.Strikethrough(false)
		case n >= 30 && n <= 37:
			st = st.Foreground(lipgloss.Color(strconv.Itoa(n - 30)))
		case n >= 90 && n <= 97:
			st = st.Foreground(lipgloss.Color(strconv.Itoa(n - 90 + 8)))
		case n >= 40 && n <= 47:
			st = st.Background(lipgloss.Color(strconv.Itoa(n - 40)))
		case n >= 100 && n <= 107:
			st = st.Background(lipgloss.Color(strconv.Itoa(n - 100 + 8)))
		case n == 39:
			st = st.UnsetForeground()
		case n == 49:
			st = st.UnsetBackground()
		case n == 38 || n == 48:
			c, used, err := sgrColor(params[i+1:])
			if err != nil {
				return st, err
			}
			i += used
			if n == 38 {
				st = st.Foreground(c)
			} else {
				st = st.Background(c)
			}
		}
	}
	return st, nil
}

// sgrColor reads the colour after a 38 or 48: "5;N" for one of 256, or "2;R;G;B". It
// returns how many parameters it took.
func sgrColor(p []int) (color.Color, int, error) {
	switch {
	case len(p) >= 2 && p[0] == 5 && p[1] <= 255:
		return lipgloss.Color(strconv.Itoa(p[1])), 2, nil
	case len(p) >= 4 && p[0] == 2 && p[1] <= 255 && p[2] <= 255 && p[3] <= 255:
		return lipgloss.Color(fmt.Sprintf("#%02x%02x%02x", p[1], p[2], p[3])), 4, nil
	}
	return nil, 0, fmt.Errorf("a colour cut short: %v", p)
}

// style returns the style LS_COLORS gives f, as ls picks it: a link by ln (or or, broken),
// a directory by its sticky and other-writable bits, a regular file by its setuid, setgid
// and execute bits and then by the end of its name, others by their type; ".." is a
// directory like any other, as in ls -a. ok is false
// when LS_COLORS says nothing about f, which then keeps the theme's colour.
func (ls *lsColors) style(f file) (lipgloss.Style, bool) {
	if ls == nil {
		return lipgloss.Style{}, false
	}
	mode := f.Mode
	if f.IsSymlink {
		if st, ok := ls.types["or"]; ok && f.BrokenLink {
			return st, true
		}
		if !ls.linkTarget || f.BrokenLink {
			st, ok := ls.types["ln"]
			return st, ok
		}
		// The target's own mode is not known, only whether it is a directory.
		mode = 0
		if f.IsDir {
			mode = fs.ModeDir
		}
	}

	key := ""
	switch {
	case mode.IsDir() || f.IsDir: // ".." of a source that gives it no mode, too
		key = "di"
		sticky, writable := mode&fs.ModeSticky != 0, mode&0o002 != 0
		if st, ok := ls.types["tw"]; ok && sticky && writable {
			return st, true
		}
		if st, ok := ls.types["ow"]; ok && writable {
			return st, true
		}
		if st, ok := ls.types["st"]; ok && sticky {
			return st, true
		}
	case mode&fs.ModeNamedPipe != 0:
		key = "pi"
	case mode&fs.ModeSocket != 0:
		key = "so"
	case mode&fs.ModeCharDevice != 0:
		key = "cd"
	case mode&fs.ModeDevice != 0:
		key = "bd"
	default: // A regular file
		for _, k := range []struct {
			key string
			set bool
		}{{"su", mode&fs.ModeSetuid != 0}, {"sg", mode&fs.ModeSetgid != 0}, {"ex", mode&0o111 != 0}} {
			if st, ok := ls.types[k.key]; ok && k.set {
				return st, true
			}
		}
		if st, ok := ls.suffix(f.Name); ok {
			return st, true
		}
		key = "fi"
	}
	st, ok := ls.types[key]
	return st, ok
}

// suffix returns the style of the newest "*suffix" entry that name ends with, in the
// suffix's own case or in any case (see resolveSuffixes).
func (ls *lsColors) suffix(name string) (lipgloss.Style, bool) {
	lower := asciiLower(name)
	for _, e := range ls.suffixes {
		if e.exact && strings.HasSuffix(name, e.suffix) || !e.exact && strings.HasSuffix(lower, e.lower) {
			return e.style, true
		}
	}
	return lipgloss.Style{}, false
}
