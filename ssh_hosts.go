package main

// The hosts of the user's ssh config, for the connect dialog: the names written on Host
// lines of ~/.ssh/config and the files it includes, with the HostName, User and Port that
// apply to each, for display only. Twin never connects with these values: the dialog hands
// the name to ssh, which reads its config itself at connect time (and so Match, tokens,
// canonicalisation and /etc/ssh/ssh_config, none of which this file evaluates).
//
// The rules:
//   - The files are read in a command (sshHostsCmd), never in Update; sshHostsMsg stores the
//     list on the model. A missing ~/.ssh/config is an empty list, not an error. A file that
//     cannot be read is an error, reported once (the same error again is not reported). At
//     most sshErrorsMax problems are named, then how many more there were.
//   - "~" is $HOME (os.UserHomeDir), where ssh takes the passwd entry's home: the two can
//     differ (HOME set by hand, sudo). The values are for display only, so it costs nothing
//     worse than a list that is not the one ssh would read.
//   - Lines are parsed as ssh's readconf does: the keyword is case-insensitive and ends at
//     whitespace or one "=" ("Key Value", "Key=Value", "Key = Value"); the arguments are split
//     as argv_split splits them (double and single quotes, a backslash escaping a quote, a
//     backslash or, outside quotes, a space), and an argument that starts with "#" ends the
//     line. A line with an unterminated quote is skipped and reported.
//   - Each Host argument is one pattern, matched whole and case-sensitively as ssh's oHost
//     matches it (no comma lists: "Host a,b" matches neither a nor b). A name is listed when
//     it has no "*" or "?", is not negated, and no negated pattern of its line matches it (so
//     "Host a !a" lists nothing). Names are listed in order of first appearance, once each,
//     compared byte for byte ("Alpha" and "alpha" are two hosts, as in ssh). A Host line with
//     no argument matches nothing; one with an empty argument is reported, and matches
//     nothing too (ssh refuses the whole config).
//   - A name that cannot be given to ssh as a host argument is dropped and counted: one that
//     is empty, longer than sshNameMax, starts with "-" (an option) or "ssh://" (a URI, any
//     case), holds one of sshRefusedChars (shell metacharacters ssh refuses, "," and "@",
//     which ssh would read as user@host), whitespace, a control or format (Cf: zero-width)
//     character or another rune unsafeRune names (a direction mark would show another name),
//     or is not UTF-8. Nothing is drawn here; the dialog draws through safeText.
//   - Include: each argument is "~"-expanded ("~/" only; "~user" is reported), relative to
//     ~/.ssh when not absolute, and globbed (filepath.Glob, sorted), dropping what glob(3)
//     would not match: a name starting with "." for a pattern component that has a wildcard
//     and does not start with "." itself. A pattern that matches nothing is ignored, as ssh
//     ignores it. Nesting stops at sshIncludeDepth (ssh's limit) and a file that includes one
//     of the files it is read from (by device and inode) is a cycle: both are reported and the
//     include skipped. At most sshConfigFiles files are read.
//   - Every path is stat'ed first and opened only if it is a regular file (opening a device
//     can have an effect of its own); it is opened O_RDONLY|O_NONBLOCK|O_NOCTTY, following
//     symlinks as ssh does, and checked again on its descriptor, so a FIFO or a device
//     swapped in never blocks. It is read up to sshConfigMax bytes, and a longer one is
//     refused whole (a cut line could read as another setting). At most sshHostsMax names are
//     listed.
//   - HostName, User and Port: the first value that applies wins, as in ssh. A setting
//     applies to a host when every enclosing Host line matches it (a Host line inside an
//     included file and the one the Include sits under); one under a Match line never does,
//     except "Match all". The work is bounded: at most sshSettingsMax settings and
//     sshPatternsMax Host patterns are kept (past either the rest of the config is left out
//     and reported), each condition is decided once per host, and pattern matching stops at
//     sshMatchBudget steps, after which no more values are filled in and a name is listed
//     without checking its line's negations (reported).
//
// Why not /etc/ssh/ssh_config: the hosts a user names are in their own config; the system
// file holds defaults (mostly "Host *") and its includes, and ssh applies them at connect
// time anyway. Reading it would only make the display values more exact.

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
)

// Limits of a read of the ssh config; variables so that tests can lower them.
var (
	sshConfigMax    int64 = 1 << 20 // Bytes of one file
	sshConfigFiles        = 256     // Files read in all, the top one included
	sshHostsMax           = 1024    // Names listed
	sshSettingsMax        = 4096    // HostName, User and Port lines kept
	sshPatternsMax        = 4096    // Host patterns kept
	sshMatchBudget        = 1 << 26 // Pattern × name bytes compared, in all
	sshIncludeDepth       = 16      // Nested includes, ssh's READCONF_MAX_DEPTH
	sshErrorsMax          = 10      // Problems named in the error
)

// sshNameMax is the longest host name kept: NI_MAXHOST less its NUL.
const sshNameMax = 1024

// sshRefusedChars are the characters ssh refuses in a host name given on its command line
// (valid_hostname, valid_ruser), plus "@", which ssh reads as user@host.
const sshRefusedChars = "'`\"$\\;&<>|(){},@"

// sshHost is a host named in the ssh config, with what the config says about it for
// display: empty when it says nothing.
type sshHost struct {
	Name     string // As written on its Host line
	HostName string
	User     string
	Port     string
}

// sshHostsMsg is the result of sshHostsCmd: the hosts, how many names were dropped as
// unusable, and what went wrong (the hosts found are kept even then).
type sshHostsMsg struct {
	seq     int
	hosts   []sshHost
	dropped int
	err     error
}

func (msg sshHostsMsg) apply(m *model) tea.Cmd {
	if msg.seq != m.sshSeq {
		return nil // A newer read is under way
	}
	m.sshHosts, m.sshDropped = msg.hosts, msg.dropped
	if msg.err == nil {
		m.sshErr = ""
		return nil
	}
	if text := msg.err.Error(); text != m.sshErr {
		m.sshErr = text
		return m.reportError(msg.err)
	}
	return nil
}

// loadSSHHosts numbers a new read of the ssh config and returns the command that does it.
func (m *model) loadSSHHosts() tea.Cmd {
	m.sshSeq++
	return sshHostsCmd(m.sshSeq)
}

// sshHostsCmd reads the hosts of the user's ssh config: $HOME/.ssh/config, which may not be
// the home ssh takes from the passwd entry (see the header).
func sshHostsCmd(seq int) tea.Cmd {
	return func() tea.Msg {
		home, err := os.UserHomeDir()
		if err != nil {
			return sshHostsMsg{seq: seq, err: fmt.Errorf("ssh hosts: %w", err)}
		}
		hosts, dropped, err := readSSHHosts(home)
		return sshHostsMsg{seq: seq, hosts: hosts, dropped: dropped, err: err}
	}
}

// sshFileKey is a config file's identity, to find an include cycle.
type sshFileKey struct{ dev, ino uint64 }

// sshCond is one level of what a setting depends on: the patterns of a Host line, or a
// Match line (never, unless "Match all"). Settings share it by pointer, so that host()
// decides each once per host.
type sshCond struct {
	patterns []string // Each possibly "!"-negated
	match    bool     // A Match line
	all      bool     // "Match all"
	none     bool     // Matches nothing: a Host line with no or an empty argument
}

// sshSetting is a HostName, User or Port line with the levels it sits under.
type sshSetting struct {
	conds []*sshCond
	key   string // "hostname", "user" or "port"
	value string
}

// sshReader is one read of the config.
type sshReader struct {
	sshDir   string
	files    int
	stack    []sshFileKey // The files being read, outermost first
	names    []string     // Listed names in order
	seen     map[string]bool
	dropped  int
	settings []sshSetting
	patterns int // Host patterns kept
	work     int // Of sshMatchBudget, spent
	errs     []error
	moreErrs int  // Problems past sshErrorsMax
	stopped  bool // A cap on settings or patterns was hit: the rest is left out

	// The caps that were hit, each reported once at the end.
	hostsCut, filesCut, setCut, patternsCut, workCut bool
}

// fail records a problem: the first sshErrorsMax by name, then a count.
func (r *sshReader) fail(err error) {
	if len(r.errs) < sshErrorsMax {
		r.errs = append(r.errs, err)
	} else {
		r.moreErrs++
	}
}

// readSSHHosts reads home/.ssh/config and what it includes.
func readSSHHosts(home string) ([]sshHost, int, error) {
	r := &sshReader{sshDir: filepath.Join(home, ".ssh"), seen: make(map[string]bool)}
	r.file(filepath.Join(r.sshDir, "config"), nil, true)
	hosts := make([]sshHost, len(r.names))
	for i, name := range r.names {
		hosts[i] = r.host(name)
	}
	// The caps come last, each once, and are never cut by sshErrorsMax.
	var caps []error
	if r.filesCut {
		caps = append(caps, fmt.Errorf("ssh config: more than %d files; the rest are not read", sshConfigFiles))
	}
	if r.hostsCut {
		caps = append(caps, fmt.Errorf("ssh config: more than %d hosts; the rest are left out", sshHostsMax))
	}
	if r.setCut {
		caps = append(caps, fmt.Errorf("ssh config: more than %d HostName, User and Port lines; the rest of the config is left out", sshSettingsMax))
	}
	if r.patternsCut {
		caps = append(caps, fmt.Errorf("ssh config: more than %d Host patterns; the rest of the config is left out", sshPatternsMax))
	}
	if r.workCut {
		caps = append(caps, errors.New("ssh config: too many patterns to match; some hosts' HostName, User and Port are not shown"))
	}
	errs := r.errs
	if r.moreErrs > 0 {
		errs = append(errs, fmt.Errorf("ssh config: and %d more problems", r.moreErrs))
	}
	return hosts, r.dropped, errors.Join(append(errs, caps...)...)
}

// host gives name with the first HostName, User and Port that apply to it. Each condition
// is decided once (held), and none after the match budget is spent.
func (r *sshReader) host(name string) sshHost {
	h := sshHost{Name: name}
	held := make(map[*sshCond]bool)
	holds := func(c *sshCond) bool {
		v, ok := held[c]
		if !ok {
			v = r.holds(c, name)
			held[c] = v
		}
		return v
	}
	for _, s := range r.settings {
		var field *string
		switch s.key {
		case "hostname":
			field = &h.HostName
		case "user":
			field = &h.User
		case "port":
			field = &h.Port
		}
		if *field != "" || slices.ContainsFunc(s.conds, func(c *sshCond) bool { return !holds(c) }) {
			continue
		}
		*field = s.value
		if h.HostName != "" && h.User != "" && h.Port != "" {
			break
		}
	}
	return h
}

// holds says whether c applies to host, spending the match budget; false once it is spent.
func (r *sshReader) holds(c *sshCond, host string) bool {
	switch {
	case c.none:
		return false
	case c.match:
		return c.all
	}
	for _, p := range c.patterns {
		r.work += (len(p) + 1) * (len(host) + 1)
	}
	if r.work > sshMatchBudget {
		r.workCut = true
		return false
	}
	return matchHostPatterns(host, c.patterns)
}

// file reads the config file at path under the levels outer. A missing top file is no error.
func (r *sshReader) file(path string, outer []*sshCond, top bool) {
	if r.stopped {
		return
	}
	if r.files >= sshConfigFiles {
		r.filesCut = true
		return
	}
	r.files++
	data, key, err := readSSHConfigFile(path)
	if err != nil {
		if !top || !errors.Is(err, os.ErrNotExist) {
			r.fail(err)
		}
		return
	}
	if slices.Contains(r.stack, key) {
		r.fail(fmt.Errorf("ssh config: %s includes itself; not read again", path))
		return
	}
	r.stack = append(r.stack, key)
	defer func() { r.stack = r.stack[:len(r.stack)-1] }()

	conds := slices.Clip(outer) // This file's Host or Match line goes after the outer levels
	for n, line := range bytes.Split(data, []byte("\n")) {
		if r.stopped {
			return
		}
		keyword, args, err := splitSSHLine(string(line))
		if err != nil {
			r.fail(fmt.Errorf("ssh config %s line %d: %w", path, n+1, err))
			continue
		}
		switch strings.ToLower(keyword) {
		case "":
		case "host":
			if r.patterns+len(args) > sshPatternsMax {
				r.patternsCut, r.stopped = true, true
				return
			}
			r.patterns += len(args)
			c := &sshCond{patterns: args, none: len(args) == 0}
			if slices.Contains(args, "") {
				c.none = true
				r.fail(fmt.Errorf("ssh config %s line %d: empty Host pattern (ssh refuses the config)", path, n+1))
			}
			conds = append(slices.Clip(outer), c)
			if !c.none {
				r.list(c)
			}
		case "match":
			conds = append(slices.Clip(outer), &sshCond{match: true, all: len(args) == 1 && strings.EqualFold(args[0], "all")})
		case "hostname", "user", "port":
			if len(args) == 0 {
				continue
			}
			if len(r.settings) >= sshSettingsMax {
				r.setCut, r.stopped = true, true
				return
			}
			r.settings = append(r.settings, sshSetting{conds: conds, key: strings.ToLower(keyword), value: args[0]})
		case "include":
			for _, a := range args {
				r.include(a, path, conds)
			}
		}
	}
}

// include reads the files arg names, from the file at from, under the levels conds.
func (r *sshReader) include(arg, from string, conds []*sshCond) {
	if len(r.stack) > sshIncludeDepth { // The top file is depth 0, as in ssh
		r.fail(fmt.Errorf("ssh config %s: includes nested more than %d deep; %s is not read", from, sshIncludeDepth, arg))
		return
	}
	pattern := arg
	switch {
	case pattern == "~" || strings.HasPrefix(pattern, "~/"):
		pattern = filepath.Join(filepath.Dir(r.sshDir), pattern[1:])
	case strings.HasPrefix(pattern, "~"):
		r.fail(fmt.Errorf("ssh config %s: include %s: only ~/ is expanded", from, arg))
		return
	case !filepath.IsAbs(pattern):
		pattern = filepath.Join(r.sshDir, pattern)
	}
	paths, err := filepath.Glob(pattern)
	if err != nil {
		r.fail(fmt.Errorf("ssh config %s: include %s: %w", from, arg, err))
		return
	}
	slices.Sort(paths)
	for _, p := range paths {
		if !dotSkipped(pattern, p) {
			r.file(p, conds, false)
		}
	}
}

// dotSkipped says whether glob(3) would leave out path, which filepath.Glob matched for
// pattern: a component starting with "." matched by a pattern component with a wildcard
// that does not start with "." itself. Components are paired from the end, since Glob
// cleans what it returns.
func dotSkipped(pattern, path string) bool {
	pc := strings.Split(filepath.Clean(pattern), "/")
	mc := strings.Split(path, "/")
	for i, j := len(pc)-1, len(mc)-1; i >= 0 && j >= 0; i, j = i-1, j-1 {
		if strings.HasPrefix(mc[j], ".") && !strings.HasPrefix(pc[i], ".") && strings.ContainsAny(pc[i], "*?[") {
			return true
		}
	}
	return false
}

// list adds the plain names among a Host line's patterns that its negated ones leave.
func (r *sshReader) list(line *sshCond) {
	for _, name := range line.patterns {
		if strings.ContainsAny(name, "*?") || strings.HasPrefix(name, "!") {
			continue
		}
		if !usableSSHHost(name) {
			r.dropped++
			continue
		}
		if r.seen[name] || r.negated(line, name) {
			continue
		}
		if len(r.names) >= sshHostsMax {
			r.hostsCut = true
			return
		}
		r.seen[name] = true
		r.names = append(r.names, name)
	}
}

// negated says whether a negated pattern of line matches name, which a positive one of it
// matches (itself). Once the match budget is spent it says no: ssh decides at connect time.
func (r *sshReader) negated(line *sshCond, name string) bool {
	for _, p := range line.patterns {
		neg, ok := strings.CutPrefix(p, "!")
		if !ok {
			continue
		}
		if r.work += (len(neg) + 1) * (len(name) + 1); r.work > sshMatchBudget {
			r.workCut = true
			return false
		}
		if globMatch(neg, name) {
			return true
		}
	}
	return false
}

// usableSSHHost says whether name can be handed to ssh as its host argument.
func usableSSHHost(name string) bool {
	if name == "" || len(name) > sshNameMax || strings.HasPrefix(name, "-") || !utf8.ValidString(name) {
		return false
	}
	if len(name) >= 6 && strings.EqualFold(name[:6], "ssh://") {
		return false
	}
	return !strings.ContainsFunc(name, func(r rune) bool {
		return strings.ContainsRune(sshRefusedChars, r) || unicode.IsSpace(r) || unicode.IsControl(r) ||
			unicode.Is(unicode.Cf, r) || unsafeRune(r, utf8.RuneLen(r))
	})
}

// readSSHConfigFile reads the config file at path, following symlinks, if it is a regular
// file of at most sshConfigMax bytes. Anything else is refused before it is opened, and the
// open never blocks on a FIFO or a device put there in between.
func readSSHConfigFile(path string) ([]byte, sshFileKey, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, sshFileKey{}, fmt.Errorf("ssh config: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, sshFileKey{}, fmt.Errorf("ssh config: %s is not a regular file; not read", path)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, sshFileKey{}, fmt.Errorf("ssh config: %w", err)
	}
	defer f.Close() //nolint:errcheck // Read only
	if info, err = f.Stat(); err != nil {
		return nil, sshFileKey{}, fmt.Errorf("ssh config: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, sshFileKey{}, fmt.Errorf("ssh config: %s is not a regular file; not read", path)
	}
	var key sshFileKey
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		key = sshFileKey{dev: st.Dev, ino: st.Ino}
	}
	data, err := io.ReadAll(io.LimitReader(f, sshConfigMax+1))
	if err != nil {
		return nil, sshFileKey{}, fmt.Errorf("ssh config: %w", err)
	}
	if int64(len(data)) > sshConfigMax {
		return nil, sshFileKey{}, fmt.Errorf("ssh config: %s is over %d bytes; not read", path, sshConfigMax)
	}
	return data, key, nil
}

// splitSSHLine splits a config line into its keyword and arguments, as ssh's readconf does
// (strdelim for the keyword, argv_split for the rest). A blank or comment line gives "".
func splitSSHLine(line string) (string, []string, error) {
	s := strings.TrimLeft(line, " \t")
	s = strings.TrimRight(s, " \t\r\n\f")
	if s == "" || s[0] == '#' {
		return "", nil, nil
	}
	end := strings.IndexAny(s, " \t=")
	if end < 0 {
		return s, nil, nil
	}
	keyword, rest := s[:end], strings.TrimLeft(s[end:], " \t")
	if strings.HasPrefix(rest, "=") {
		rest = strings.TrimLeft(rest[1:], " \t")
	}
	args, err := splitSSHArgs(rest)
	return keyword, args, err
}

// splitSSHArgs is ssh's argv_split with comments ending the line.
func splitSSHArgs(s string) ([]string, error) {
	var args []string
	i := 0
	for {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= len(s) || s[i] == '#' {
			return args, nil
		}
		var arg []byte
		var quote byte
	scan:
		for ; i < len(s); i++ {
			c := s[i]
			switch {
			case c == '\\' && i+1 < len(s) && (s[i+1] == '\'' || s[i+1] == '"' || s[i+1] == '\\' || (quote == 0 && s[i+1] == ' ')):
				i++
				arg = append(arg, s[i])
			case quote == 0 && (c == ' ' || c == '\t'):
				break scan
			case quote == 0 && (c == '"' || c == '\''):
				quote = c
			case quote != 0 && c == quote:
				quote = 0
			default:
				arg = append(arg, c)
			}
		}
		if quote != 0 {
			return nil, errors.New("unterminated quote")
		}
		args = append(args, string(arg))
	}
}

// matchHostPatterns is how ssh's oHost matches host against a Host line: true when a
// pattern matches it and no negated one does, case-sensitively.
func matchHostPatterns(host string, patterns []string) bool {
	matched := false
	for _, p := range patterns {
		if neg, ok := strings.CutPrefix(p, "!"); ok {
			if globMatch(neg, host) {
				return false
			}
		} else if !matched && globMatch(p, host) {
			matched = true
		}
	}
	return matched
}

// globMatch matches s against a pattern of "*" and "?" in time linear in their product:
// a star backtracks to the last star only, never further.
func globMatch(pattern, s string) bool {
	p, i := 0, 0
	star, mark := -1, 0
	for i < len(s) {
		switch {
		case p < len(pattern) && (pattern[p] == '?' || pattern[p] == s[i]):
			p++
			i++
		case p < len(pattern) && pattern[p] == '*':
			star, mark = p, i
			p++
		case star >= 0:
			p = star + 1
			mark++
			i = mark
		default:
			return false
		}
	}
	for p < len(pattern) && pattern[p] == '*' {
		p++
	}
	return p == len(pattern)
}
