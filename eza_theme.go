package main

// The colours of eza's theme.yml, with [theme] eza. The rules:
//
//   - Where: eza = true reads $EZA_CONFIG_DIR/theme.yml when EZA_CONFIG_DIR is an absolute
//     path, else $XDG_CONFIG_HOME/eza/theme.yml (~/.config/eza/theme.yml), as eza looks for it;
//     theme.yaml in the same folder is read when there is no theme.yml. With EZA_CONFIG_DIR set
//     there is no fallback to the XDG folder. A relative EZA_CONFIG_DIR is ignored, and logged:
//     eza would read it from its working folder, which for Twin is no fixed place. No file is
//     not an error (eza then uses its defaults): the log says where Twin looked. A path that is
//     there but leads nowhere (a dangling symlink) is reported. eza = "PATH" (absolute, or
//     starting with ~/) reads that file, and a missing one is an error.
//   - When: loadConfig reads it, so at start and in the config's watch command, never in
//     Update. The config's watch also stamps the theme file (ezaStamp), so an edit of it alone
//     restyles. A mistake in the theme file does not refuse the config: it is reported, and the
//     theme is left out (a file Twin cannot read or parse) or applied without the entries in
//     error (a colour it cannot read).
//   - Reading: the path is stat'ed and opened only if it is a regular file, opened
//     O_NONBLOCK|O_NOCTTY and checked again on its descriptor, so a FIFO or a device never
//     blocks; a file over ezaThemeMax is refused whole, as is one that is not UTF-8. The size
//     cap is what bounds the parser's memory: yaml.v3 builds the whole node tree before Twin
//     can count it (about 1.5 KiB of heap per byte of a dense flow list), so it is kept small,
//     64 KiB, many times a real theme. The parser bounds nesting at 10,000 levels itself; the
//     document is then counted, without following aliases, and refused over ezaNodeMax nodes. Twin reads the
//     node tree by hand, only at the few places eza's schema has colours, and resolves an
//     alias only where it reads a value, one hop at a time (ezaAliasHops), never expanding a
//     tree: an alias bomb costs what its text costs.
//   - What: only colours that have a token (ezaTokens) or name a file (filenames, extensions)
//     are used; the sections and keys of eza's schema that are left out are listed once per
//     reading of the config (ezaIgnored). Keys eza does not know are ignored without a word,
//     as eza ignores them.
//   - Precedence, as eza's (which loads theme.yml and then lays LS_COLORS and EZA_COLORS over
//     it): a token gets [theme.colors]' colour, else theme.yml's, else the theme's. With
//     [theme] ls_colors, LS_COLORS then comes over that palette as it always does (styles.entry):
//     a type it sets (di, ex, ln, or...) wins over theme.yml's kind, and a suffix, su or sg it
//     matches wins over theme.yml's filenames and extensions (lsColors.beforeNames); its fi does
//     not, since in eza a name's colour beats the plain file's. Twin does not read EZA_COLORS.
//   - Like [theme.colors], all of it is left out on a terminal of 16 colours (unless the theme
//     is ansi) and without colour (themeConfig.ownColors).
//   - A name's style keeps the foreground, bold and italic; the background is left out, so the
//     cursor row reads, and so are underline and reverse, which would look like a selection.

import (
	"bytes"
	"errors"
	"fmt"
	"image/color"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
	"go.yaml.in/yaml/v3"
)

const (
	ezaThemeMax  = 64 << 10 // Bytes of a theme file
	ezaNodeMax   = 20_000   // YAML nodes in it, aliases not followed
	ezaNamesMax  = 4096     // filenames and extensions entries kept, together
	ezaAliasHops = 8        // Aliases followed from one value to what it stands for
)

// ezaTokens maps the keys of theme.yml to the palette's tokens.
var ezaTokens = map[string]string{
	"filekinds.directory":  "dir",
	"filekinds.executable": "exec",
	"filekinds.symlink":    "symlink",
	"broken_symlink":       "symlink.broken",
	"git.modified":         "git.modified",
	"git.new":              "git.untracked",
	"git.conflicted":       "git.conflicted",
	"git.ignored":          "git.ignored",
	"size.number_byte":     "size.b",
	"size.number_kilo":     "size.kb",
	"size.number_mega":     "size.mb",
	"size.number_giga":     "size.gb",
	"punctuation":          "muted",
}

// ezaSections are eza's sections of styles (each a mapping of keys to styles) and
// ezaStyles its single styles; together with filenames and extensions they are eza's
// schema, of which what ezaTokens does not name is listed as left out.
var (
	ezaSections = map[string][]string{
		"filekinds": {"normal", "directory", "symlink", "pipe", "block_device", "char_device", "socket", "special", "executable", "mount_point"},
		"perms": {"user_read", "user_write", "user_execute_file", "user_execute_other", "group_read", "group_write", "group_execute",
			"other_read", "other_write", "other_execute", "special_user_file", "special_other", "attribute"},
		"size": {"major", "minor", "number_byte", "number_kilo", "number_mega", "number_giga", "number_huge",
			"unit_byte", "unit_kilo", "unit_mega", "unit_giga", "unit_huge"},
		"users":            {"user_you", "user_root", "user_other", "group_yours", "group_other", "group_root"},
		"links":            {"normal", "multi_link_file"},
		"git":              {"new", "modified", "deleted", "renamed", "typechange", "ignored", "conflicted"},
		"git_repo":         {"branch_main", "branch_other", "git_clean", "git_dirty"},
		"security_context": {"colon", "user", "role", "typ", "range"},
		"file_type":        {"image", "video", "music", "lossless", "crypto", "document", "compressed", "temp", "compiled", "build", "source"},
	}
	ezaStyles = []string{"punctuation", "date", "inode", "blocks", "header", "octal", "flags", "symlink_path",
		"control_char", "broken_symlink", "broken_path_overlay"}
)

// ezaColors are eza's names of the terminal's 16 colours, in lower case without "_", "-" or
// spaces, as eza's (nu_ansi_term's) colours: White is SGR 37, the plain one (7), and
// LightGray SGR 97, the bright one (15).
var ezaColors = map[string]int{
	"black": 0, "red": 1, "green": 2, "yellow": 3, "blue": 4, "purple": 5, "magenta": 5, "cyan": 6,
	"white": 7, "darkgray": 8, "darkgrey": 8, "lightred": 9, "lightgreen": 10,
	"lightyellow": 11, "lightblue": 12, "lightpurple": 13, "lightmagenta": 13, "lightcyan": 14, "lightgray": 15, "lightgrey": 15,
}

// ezaTheme is what Twin takes of a theme file.
type ezaTheme struct {
	tokens  map[string]color.Color // By token name
	names   *ezaNames              // nil without filenames or extensions
	ignored []string               // eza's keys in the file that Twin does not use, sorted
}

// ezaNames are the styles theme.yml gives names: whole names and extensions.
type ezaNames struct {
	names map[string]lipgloss.Style // By the whole name, as written
	exts  map[string]lipgloss.Style // By the extension in lower case, without the dot
}

// style returns the style theme.yml gives f: a regular file (not executable, which has its
// kind's colour, as in eza) by its whole name, then by the extension after its last dot in
// lower case. eza lowers the file's extension but not the theme's key, so its "RS" matches
// nothing; Twin lowers both, so a key in any case matches, which is more lenient than eza.
func (e *ezaNames) style(f file) (lipgloss.Style, bool) {
	if e == nil || f.IsParent || kindOf(f) != kindFile || !f.Mode.IsRegular() {
		return lipgloss.Style{}, false
	}
	if st, ok := e.names[f.Name]; ok {
		return st, true
	}
	if i := strings.LastIndexByte(f.Name, '.'); i >= 0 && i < len(f.Name)-1 {
		if st, ok := e.exts[asciiLower(f.Name[i+1:])]; ok {
			return st, true
		}
	}
	return lipgloss.Style{}, false
}

// beforeNames reports whether LS_COLORS gives the regular file f a style of its own that
// comes before theme.yml's filenames and extensions: setuid or setgid, or a suffix. Its fi,
// the style of any file, does not: in eza a name's colour beats it.
func (ls *lsColors) beforeNames(f file) bool {
	if ls == nil {
		return false
	}
	if _, ok := ls.types["su"]; ok && f.Mode&fs.ModeSetuid != 0 {
		return true
	}
	if _, ok := ls.types["sg"]; ok && f.Mode&fs.ModeSetgid != 0 {
		return true
	}
	_, ok := ls.suffix(f.Name)
	return ok
}

// ezaStamp is the theme file's state as last read: the paths it may be at and their stamps.
// It is comparable, so a change shows as an ezaStamp that differs.
type ezaStamp struct {
	paths  [2]string
	stamps [2]fileStamp
}

// now stamps the same paths again.
func (s ezaStamp) now() ezaStamp {
	for i, p := range s.paths {
		if p != "" {
			s.stamps[i] = stampOf(p)
		}
	}
	return s
}

// ezaLoad is what loadConfig found of the theme file, kept on the theme's config.
type ezaLoad struct {
	theme *ezaTheme // nil when no theme is used
	path  string    // The file read
	stamp ezaStamp
	err   error    // What could not be read: reported, not a mistake of the config
	none  string   // With eza = true and no file: where Twin looked
	notes []string // Other things to log, such as an EZA_CONFIG_DIR left out
}

// ezaOn reports whether [theme] eza asks for a theme file.
func (t themeConfig) ezaOn() bool {
	b, ok := t.Eza.(bool)
	return (ok && b) || t.ezaFile() != ""
}

// ezaFile is the path [theme] eza names, "" when it is not a string.
func (t themeConfig) ezaFile() string {
	s, _ := t.Eza.(string)
	return s
}

// checkEza reports an [theme] eza that is not true, false or a path Twin can read.
func (t themeConfig) checkEza() error {
	switch v := t.Eza.(type) {
	case nil, bool:
		return nil
	case string:
		if filepath.IsAbs(v) || strings.HasPrefix(v, "~/") {
			return nil
		}
		return fmt.Errorf("theme.eza: %q is not an absolute path; write true, false, or a path such as \"~/.config/eza/theme.yml\"", v)
	}
	return fmt.Errorf("theme.eza: %v is not a choice; write true, false, or the path of a theme.yml", t.Eza)
}

// ezaCandidates are the paths eza = true looks at, in order, as eza does, and a note when
// EZA_CONFIG_DIR is set but relative, which is left out.
func ezaCandidates(getenv func(string) string) ([]string, string, error) {
	dir := getenv("EZA_CONFIG_DIR")
	note := ""
	if dir != "" && !filepath.IsAbs(dir) {
		note = fmt.Sprintf("[theme] eza: EZA_CONFIG_DIR %q is not an absolute path; not used", dir)
	}
	if !filepath.IsAbs(dir) {
		base := getenv("XDG_CONFIG_HOME")
		if !filepath.IsAbs(base) {
			home, err := os.UserHomeDir()
			if err != nil {
				return nil, note, err
			}
			base = filepath.Join(home, ".config")
		}
		dir = filepath.Join(base, "eza")
	}
	return []string{filepath.Join(dir, "theme.yml"), filepath.Join(dir, "theme.yaml")}, note, nil
}

// loadEza finds and reads the theme file [theme] eza asks for. It runs in loadConfig.
func (t themeConfig) loadEza(getenv func(string) string) ezaLoad {
	if !t.ezaOn() {
		return ezaLoad{}
	}
	var paths []string
	var l ezaLoad
	if p := t.ezaFile(); p != "" {
		if rest, ok := strings.CutPrefix(p, "~/"); ok {
			home, err := os.UserHomeDir()
			if err != nil {
				return ezaLoad{err: fmt.Errorf("theme.eza: %w", err)}
			}
			p = filepath.Join(home, rest)
		}
		paths = []string{p}
	} else {
		var note string
		var err error
		if paths, note, err = ezaCandidates(getenv); err != nil {
			return ezaLoad{err: fmt.Errorf("theme.eza: %w", err)}
		}
		if note != "" {
			l.notes = append(l.notes, note)
		}
	}
	copy(l.stamp.paths[:], paths)
	l.stamp = l.stamp.now() // Before reading, so a write while it is read is seen next time
	for _, p := range paths {
		if _, err := os.Lstat(p); err != nil && len(paths) > 1 {
			continue // Not there: the next one (a dangling symlink is there, and reported)
		}
		l.path = p
		data, err := readEzaFile(p)
		if err != nil {
			l.err = err
			return l
		}
		th, err := parseEzaTheme(data)
		l.theme, l.err = th, err
		if l.err != nil {
			l.err = fmt.Errorf("%s: %w", p, l.err)
		}
		return l
	}
	l.none = strings.Join(paths, " or ")
	return l
}

// readEzaFile reads the theme file at path, only if it is a regular file of at most
// ezaThemeMax bytes.
func readEzaFile(path string) ([]byte, error) {
	notRegular := fmt.Errorf("eza theme: %s is not a regular file; not read", path)
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		if link, lerr := os.Lstat(path); lerr == nil && link.Mode()&fs.ModeSymlink != 0 {
			return nil, fmt.Errorf("eza theme: %s is a symlink to nothing; not read", path)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("eza theme: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, notRegular
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("eza theme: %w", err)
	}
	defer f.Close() //nolint:errcheck // Read only
	if info, err = f.Stat(); err != nil {
		return nil, fmt.Errorf("eza theme: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, notRegular
	}
	data, err := io.ReadAll(io.LimitReader(f, ezaThemeMax+1))
	if err != nil {
		return nil, fmt.Errorf("eza theme: %w", err)
	}
	if len(data) > ezaThemeMax {
		return nil, fmt.Errorf("eza theme: %s is over %d bytes; not read", path, ezaThemeMax)
	}
	return data, nil
}

// errEzaShape is a theme file whose top is not a mapping of eza's sections.
var errEzaShape = errors.New("not an eza theme: the file is not a mapping of sections such as filekinds and git")

// parseEzaTheme reads a theme file's text. A theme it cannot read at all is an error and no
// theme; a value it cannot read leaves that value out, with an error naming it, and the
// rest of the theme.
func parseEzaTheme(data []byte) (*ezaTheme, error) {
	if len(data) > ezaThemeMax {
		return nil, fmt.Errorf("over %d bytes; not read", ezaThemeMax)
	}
	if !utf8.Valid(data) {
		return nil, errors.New("not UTF-8")
	}
	var doc yaml.Node
	if err := yaml.NewDecoder(bytes.NewReader(data)).Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return &ezaTheme{tokens: map[string]color.Color{}}, nil // An empty file: nothing to use
		}
		return nil, err
	}
	if n := countNodes(&doc, ezaNodeMax); n > ezaNodeMax {
		return nil, fmt.Errorf("over %d YAML nodes; not read", ezaNodeMax)
	}
	top := deref(&doc)
	if top.Kind == yaml.DocumentNode && len(top.Content) == 1 {
		top = deref(top.Content[0])
	}
	if top.Kind == yaml.ScalarNode && top.Tag == "!!null" {
		return &ezaTheme{tokens: map[string]color.Color{}}, nil
	}
	if top.Kind != yaml.MappingNode {
		return nil, errEzaShape
	}

	th := &ezaTheme{tokens: make(map[string]color.Color)}
	var errs []error
	ignored := make(map[string]bool)
	style := func(key string, n *yaml.Node) (ezaStyle, bool) {
		st, err := parseEzaStyle(n) // With a mistake, what could be read of it
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", key, err))
		}
		return st, err == nil
	}
	token := func(section, key string, n *yaml.Node) {
		tok, ok := ezaTokens[key]
		if !ok {
			if ezaUsed(section) {
				ignored[key] = true
			} else {
				ignored[section] = true // A section Twin uses nothing of is named alone
			}
			return
		}
		st, ok := style(key, n)
		if st.fg == nil {
			if ok && !st.fgDefault {
				ignored[key+" (no foreground)"] = true
			}
			return
		}
		th.tokens[tok] = st.fg
	}
	names := &ezaNames{names: make(map[string]lipgloss.Style), exts: make(map[string]lipgloss.Style)}
	for k, v := range pairs(top) {
		switch {
		case k == "filenames" || k == "extensions":
			m := deref(v)
			if m.Kind != yaml.MappingNode {
				errs = append(errs, fmt.Errorf("%s: not a mapping of names to styles", k))
				continue
			}
			for name, entry := range pairs(m) {
				if name == "" {
					continue
				}
				if len(names.names)+len(names.exts) >= ezaNamesMax {
					ignored[fmt.Sprintf("%s past %d entries", k, ezaNamesMax)] = true
					break
				}
				st, icon, err := parseEzaNameEntry(entry)
				if err != nil {
					errs = append(errs, fmt.Errorf("%s.%s: %w", k, name, err))
					continue
				}
				if icon {
					ignored["icons"] = true
				}
				if st == nil {
					continue
				}
				if k == "filenames" {
					names.names[name] = *st
				} else {
					names.exts[asciiLower(strings.TrimPrefix(name, "."))] = *st
				}
			}
		case ezaSections[k] != nil:
			m := deref(v)
			if m.Kind != yaml.MappingNode {
				errs = append(errs, fmt.Errorf("%s: not a mapping of styles", k))
				continue
			}
			for sub, sv := range pairs(m) {
				if slices.Contains(ezaSections[k], sub) {
					token(k, k+"."+sub, sv)
				}
			}
		case slices.Contains(ezaStyles, k):
			token(k, k, v)
		}
	}
	if len(names.names)+len(names.exts) > 0 {
		th.names = names
	}
	th.ignored = slices.Sorted(func(yield func(string) bool) {
		for k := range ignored {
			if !yield(k) {
				return
			}
		}
	})
	return th, errors.Join(errs...)
}

// ezaUsed reports whether Twin takes any key of section (or the single style section).
func ezaUsed(section string) bool {
	for key := range ezaTokens {
		if key == section || strings.HasPrefix(key, section+".") {
			return true
		}
	}
	return false
}

// ezaStyle is what Twin reads of an eza style: the foreground (nil without one; fgDefault
// when it is "Default", the terminal's text) and two attributes.
type ezaStyle struct {
	fg           color.Color
	fgDefault    bool
	bold, italic bool
}

// parseEzaStyle reads a style: a mapping with foreground, is_bold, is_italic and others
// Twin leaves out (background, is_underline...).
func parseEzaStyle(n *yaml.Node) (ezaStyle, error) {
	n = deref(n)
	if n.Kind == yaml.ScalarNode && n.Tag == "!!null" {
		return ezaStyle{}, nil
	}
	if n.Kind != yaml.MappingNode {
		return ezaStyle{}, errors.New("not a style; write a mapping such as {foreground: Blue, is_bold: true}")
	}
	var st ezaStyle
	var errs []error
	for k, v := range pairs(n) {
		switch k {
		case "foreground":
			c, def, err := parseEzaColor(v)
			if err != nil {
				errs = append(errs, fmt.Errorf("foreground: %w", err))
			}
			st.fg, st.fgDefault = c, def
		case "is_bold", "is_italic":
			b, err := ezaBool(v)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", k, err))
			}
			if k == "is_bold" {
				st.bold = b
			} else {
				st.italic = b
			}
		}
	}
	return st, errors.Join(errs...)
}

// parseEzaNameEntry reads an entry of filenames or extensions: {filename: STYLE, icon: ...}.
// It returns the name's style (nil without one) and whether the entry has an icon, which
// Twin leaves out (its icons are its own, see icons.go).
func parseEzaNameEntry(n *yaml.Node) (*lipgloss.Style, bool, error) {
	n = deref(n)
	if n.Kind == yaml.ScalarNode && n.Tag == "!!null" {
		return nil, false, nil
	}
	if n.Kind != yaml.MappingNode {
		return nil, false, errors.New("not an entry; write a mapping such as {filename: {foreground: Red}}")
	}
	var out *lipgloss.Style
	icon := false
	var err error
	for k, v := range pairs(n) {
		switch k {
		case "icon":
			icon = true
		case "filename":
			var st ezaStyle
			if st, err = parseEzaStyle(v); err != nil {
				return nil, icon, fmt.Errorf("filename: %w", err)
			}
			s := lipgloss.NewStyle().Bold(st.bold).Italic(st.italic)
			if st.fg != nil {
				s = s.Foreground(st.fg)
			}
			out = &s
		}
	}
	return out, icon, nil
}

// parseEzaColor reads a colour as eza writes them: a name of the 16 ("Blue", "LightRed",
// any case), "Default" (the terminal's text: no colour, def), a number from 0 to 255, or
// "#rrggbb" ("#rgb" too).
func parseEzaColor(n *yaml.Node) (c color.Color, def bool, err error) {
	n = deref(n)
	if n.Kind != yaml.ScalarNode {
		return nil, false, errors.New("not a colour; write a name such as Blue, a number from 0 to 255 or \"#rrggbb\"")
	}
	s := strings.TrimSpace(n.Value)
	if n.Tag == "!!null" {
		return nil, true, nil
	}
	if hex, ok := strings.CutPrefix(s, "#"); ok {
		if _, err := strconv.ParseUint(hex, 16, 32); err == nil && (len(hex) == 3 || len(hex) == 6) {
			return lipgloss.Color(s), false, nil
		}
	} else if v, err := strconv.Atoi(s); err == nil && v >= 0 && v <= 255 && (n.Tag == "!!int" || n.Tag == "!!str") {
		return lipgloss.Color(strconv.Itoa(v)), false, nil
	}
	name := strings.ToLower(strings.NewReplacer("_", "", "-", "", " ", "").Replace(s))
	if name == "default" {
		return nil, true, nil
	}
	if v, ok := ezaColors[name]; ok {
		return lipgloss.Color(strconv.Itoa(v)), false, nil
	}
	return nil, false, fmt.Errorf("%q is not a colour; write a name such as Blue, a number from 0 to 255 or \"#rrggbb\"", truncateMiddle(s, 40))
}

// ezaBool reads true or false.
func ezaBool(n *yaml.Node) (bool, error) {
	n = deref(n)
	if n.Kind == yaml.ScalarNode && n.Tag == "!!bool" {
		var b bool
		if err := n.Decode(&b); err == nil {
			return b, nil
		}
	}
	return false, errors.New("write true or false")
}

// deref follows aliases to the node they stand for, at most ezaAliasHops, and gives an
// empty node for one that goes on (a loop).
func deref(n *yaml.Node) *yaml.Node {
	for range ezaAliasHops {
		if n == nil {
			return &yaml.Node{}
		}
		if n.Kind != yaml.AliasNode {
			return n
		}
		n = n.Alias
	}
	return &yaml.Node{}
}

// pairs yields a mapping's keys, as strings, with their values. A key that is not a
// scalar is skipped.
func pairs(m *yaml.Node) func(yield func(string, *yaml.Node) bool) {
	return func(yield func(string, *yaml.Node) bool) {
		for i := 0; i+1 < len(m.Content); i += 2 {
			k := deref(m.Content[i])
			if k.Kind != yaml.ScalarNode {
				continue
			}
			if !yield(k.Value, m.Content[i+1]) {
				return
			}
		}
	}
}

// countNodes counts the nodes of the tree at n, without following aliases, and stops past
// limit. It walks with a stack, so the depth costs no recursion.
func countNodes(n *yaml.Node, limit int) int {
	count := 0
	stack := []*yaml.Node{n}
	for len(stack) > 0 && count <= limit {
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		count++
		stack = append(stack, top.Content...)
	}
	return count
}

// ezaNotices logs, once for each reading of the config (setConfig), what of the eza theme
// file Twin leaves out, or that eza = true found no file.
func (m *model) ezaNotices() {
	l := m.cfg.Theme.eza
	for _, note := range l.notes {
		m.logNotice(note)
	}
	switch {
	case l.none != "":
		m.logNotice(fmt.Sprintf("[theme] eza: no eza theme at %s; the theme's own colours stay", l.none))
	case l.theme != nil && len(l.theme.ignored) > 0:
		m.logNotice(fmt.Sprintf("eza theme %s: not used by Twin: %s", l.path, strings.Join(l.theme.ignored, ", ")))
	}
}
