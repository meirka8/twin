package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// sshHome makes a temporary HOME with ~/.ssh and the files given (relative to ~/.ssh).
func sshHome(t *testing.T, files map[string]string) (home, sshDir string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	sshDir = filepath.Join(home, ".ssh")
	for name, text := range files {
		path := filepath.Join(sshDir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return home, sshDir
}

func hostNames(hosts []sshHost) []string {
	names := make([]string, len(hosts))
	for i, h := range hosts {
		names[i] = h.Name
	}
	return names
}

func readHostsOK(t *testing.T, home string) []sshHost {
	t.Helper()
	hosts, _, err := readSSHHosts(home)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	return hosts
}

func TestSSHHostsMissingConfig(t *testing.T) {
	home := t.TempDir()
	hosts, dropped, err := readSSHHosts(home)
	if err != nil || len(hosts) != 0 || dropped != 0 {
		t.Fatalf("missing config: hosts %v dropped %d err %v", hosts, dropped, err)
	}
}

func TestSSHHostsSyntax(t *testing.T) {
	home, _ := sshHome(t, map[string]string{"config": `# A comment
   # indented comment

HOST alpha
  hostname alpha.example.org
  USER=ann
  Port = 2222
Host=beta "gamma" 'delta' # trailing comment
	HostName	"b.example.org"
Host epsilon\ zeta
Host eta,theta
host Alpha
  User later
Host alpha
  User never
`})
	hosts, dropped, err := readSSHHosts(home)
	if err != nil {
		t.Fatal(err)
	}
	// "Host eta,theta" is one pattern, as in ssh, and a comma is no host name; Alpha and alpha
	// are two hosts, each with its own settings, and alpha is listed once.
	want := []sshHost{
		{Name: "alpha", HostName: "alpha.example.org", User: "ann", Port: "2222"},
		{Name: "beta", HostName: "b.example.org"},
		{Name: "gamma", HostName: "b.example.org"},
		{Name: "delta", HostName: "b.example.org"},
		{Name: "Alpha", User: "later"},
	}
	if !reflect.DeepEqual(hosts, want) {
		t.Fatalf("got %+v\nwant %+v", hosts, want)
	}
	if dropped != 2 {
		t.Errorf("dropped %d, want 2 (epsilon zeta, eta,theta)", dropped)
	}
}

// A literal comma in a Host pattern matches only a name with that comma, never the parts.
func TestSSHHostsCommaIsLiteral(t *testing.T) {
	home, _ := sshHome(t, map[string]string{"config": "Host a,b\n  User ab\nHost a b\n"})
	hosts := readHostsOK(t, home)
	want := []sshHost{{Name: "a"}, {Name: "b"}}
	if !reflect.DeepEqual(hosts, want) {
		t.Fatalf("got %+v, want %+v", hosts, want)
	}
}

func TestSSHHostsHostWithoutPatterns(t *testing.T) {
	home, _ := sshHome(t, map[string]string{"config": "Host\n  User nobody\nHost a\nHost \"\" b\n  Port 1\n"})
	hosts, _, err := readSSHHosts(home)
	if want := []sshHost{{Name: "a"}}; !reflect.DeepEqual(hosts, want) {
		t.Fatalf("got %+v, want %+v", hosts, want)
	}
	if err == nil || !strings.Contains(err.Error(), "line 4: empty Host pattern") {
		t.Fatalf("empty pattern not reported: %v", err)
	}
}

func TestSSHHostsWildcardsAndNegation(t *testing.T) {
	home, _ := sshHome(t, map[string]string{"config": `
Host * !nope
  User everyone
Host web-? db* plain !skip
Host a !b
Host self !self
Host ab !a*
Host c
  Port 22
Host !c c2
`})
	hosts := readHostsOK(t, home)
	if got, want := hostNames(hosts), []string{"plain", "a", "c", "c2"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("names %v, want %v", got, want)
	}
	// "Host *" comes first, so its User wins for every host, as in ssh; c's Port is its own.
	for _, h := range hosts {
		if h.User != "everyone" {
			t.Errorf("%s: user %q, want everyone", h.Name, h.User)
		}
	}
	if hosts[2].Port != "22" || hosts[3].Port != "" {
		t.Errorf("ports %+v", hosts)
	}
}

func TestSSHHostsMatchBlocks(t *testing.T) {
	home, _ := sshHome(t, map[string]string{"config": `
Host one
Match host one exec "true"
  User matched
  HostName matched.example
Match canonical all
  HostName canonical.example
Host two
  User two-user
Match all
  Port 2200
`})
	hosts := readHostsOK(t, home)
	want := []sshHost{{Name: "one", Port: "2200"}, {Name: "two", User: "two-user", Port: "2200"}}
	if !reflect.DeepEqual(hosts, want) {
		t.Fatalf("got %+v, want %+v", hosts, want)
	}
}

func TestSSHHostsIncludes(t *testing.T) {
	home, sshDir := sshHome(t, map[string]string{
		"config": `Include conf.d/*.conf ~/.ssh/extra "nothing/*"
Host top
Host web
  Include web.inc
Host other
`,
		"conf.d/20-b.conf": "Host b\n",
		"conf.d/10-a.conf": "Host a\nInclude deeper\n",
		"conf.d/skip.txt":  "Host never\n",
		"deeper":           "Host deep\n",
		"extra":            "Host extra\n",
		// Under "Host web": settings before a Host line apply to web only; its own Host
		// line applies only to hosts that match both.
		"web.inc": "User webuser\nHost web inner\n  Port 8022\n",
	})
	if err := os.WriteFile(filepath.Join(sshDir, "abs"), []byte("Host absolute\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(sshDir, "config"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("Include " + filepath.Join(sshDir, "abs") + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	hosts := readHostsOK(t, home)
	want := []string{"a", "deep", "b", "extra", "top", "web", "inner", "other", "absolute"}
	if got := hostNames(hosts); !reflect.DeepEqual(got, want) {
		t.Fatalf("names %v, want %v", got, want)
	}
	for _, h := range hosts {
		switch h.Name {
		case "web":
			if h.User != "webuser" || h.Port != "8022" {
				t.Errorf("web: %+v", h)
			}
		case "inner", "other":
			if h.User != "" || h.Port != "" {
				t.Errorf("%s got web's settings: %+v", h.Name, h)
			}
		}
	}
}

func TestSSHHostsIncludeCycle(t *testing.T) {
	home, sshDir := sshHome(t, map[string]string{
		"config": "Host first\nInclude a\n",
		"a":      "Host in-a\nInclude b\n",
		"b":      "Host in-b\nInclude config\n",
	})
	// A symlink to the config is the same file: still a cycle.
	if err := os.Symlink("config", filepath.Join(sshDir, "alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "b"), []byte("Host in-b\nInclude alias\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hosts, _, err := readSSHHosts(home)
	if got, want := hostNames(hosts), []string{"first", "in-a", "in-b"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("names %v, want %v", got, want)
	}
	if err == nil || !strings.Contains(err.Error(), "includes itself") {
		t.Fatalf("cycle not reported: %v", err)
	}
}

func TestSSHHostsIncludeDepth(t *testing.T) {
	files := map[string]string{"config": "Include f1\n"}
	for i := 1; i <= 20; i++ {
		files["f"+strconv.Itoa(i)] = "Host h" + strconv.Itoa(i) + "\nInclude f" + strconv.Itoa(i+1) + "\n"
	}
	home, _ := sshHome(t, files)
	hosts, _, err := readSSHHosts(home)
	if len(hosts) != sshIncludeDepth { // As ssh: the top file at depth 0, includes to depth 16
		t.Fatalf("read %d nested files' hosts, want %d: %v", len(hosts), sshIncludeDepth, hostNames(hosts))
	}
	if err == nil || !strings.Contains(err.Error(), "nested more than") {
		t.Fatalf("depth not reported: %v", err)
	}
}

func TestSSHHostsHostileNames(t *testing.T) {
	home, _ := sshHome(t, map[string]string{"config": "Host -oProxyCommand=evil ok \"has space\" \"tab\there\" \"bell\x07\" \"rtl\u202eexe\" \xff\xfe good\n" +
		"Host user@host ssh://x SSH://y semi\\;colon \"$(x)\" back\\`tick a,b \"q'uote\" \"zero\u200bwidth\" \"bom\ufeffx\" ssh:/fine\n"})
	hosts, dropped, err := readSSHHosts(home)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := hostNames(hosts), []string{"ok", "good", "ssh:/fine"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("names %q, want %q", got, want)
	}
	if dropped != 16 {
		t.Errorf("dropped %d, want 16", dropped)
	}
}

func TestSSHHostsUnterminatedQuote(t *testing.T) {
	home, _ := sshHome(t, map[string]string{"config": "Host \"open\nHost fine\n"})
	hosts, _, err := readSSHHosts(home)
	if got := hostNames(hosts); !reflect.DeepEqual(got, []string{"fine"}) {
		t.Fatalf("names %v", got)
	}
	if err == nil || !strings.Contains(err.Error(), "line 1: unterminated quote") {
		t.Fatalf("error %v", err)
	}
}

// A FIFO or a device named by an include is refused without being waited on: the test hangs
// (and times out) if the open or the read blocks.
func TestSSHHostsSpecialFiles(t *testing.T) {
	home, sshDir := sshHome(t, map[string]string{"config": "Include fifo /dev/zero dir\nHost after\n"})
	if err := unix.Mkfifo(filepath.Join(sshDir, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(sshDir, "dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	hosts, _, err := readSSHHosts(home)
	if got := hostNames(hosts); !reflect.DeepEqual(got, []string{"after"}) {
		t.Fatalf("names %v", got)
	}
	if err == nil || strings.Count(err.Error(), "not a regular file") != 3 {
		t.Fatalf("special files not reported: %v", err)
	}
}

func TestSSHHostsTopIsFIFO(t *testing.T) {
	home, sshDir := sshHome(t, nil)
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(sshDir, "config"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readSSHHosts(home); err == nil {
		t.Fatal("a FIFO config read without an error")
	}
}

func TestSSHHostsSizeCap(t *testing.T) {
	old := sshConfigMax
	sshConfigMax = 64
	defer func() { sshConfigMax = old }()
	home, _ := sshHome(t, map[string]string{
		"config": "Include big\nHost small\n",
		"big":    "Host big\n" + strings.Repeat("# filler\n", 20),
	})
	hosts, _, err := readSSHHosts(home)
	if got := hostNames(hosts); !reflect.DeepEqual(got, []string{"small"}) {
		t.Fatalf("names %v", got)
	}
	if err == nil || !strings.Contains(err.Error(), "over 64 bytes") {
		t.Fatalf("error %v", err)
	}
}

func TestSSHHostsCountCap(t *testing.T) {
	withCap(t, &sshHostsMax, 3)
	home, _ := sshHome(t, map[string]string{"config": "Host a b c d e\n"})
	hosts, _, err := readSSHHosts(home)
	if len(hosts) != 3 || err == nil || !strings.Contains(err.Error(), "more than 3 hosts") {
		t.Fatalf("hosts %v err %v", hostNames(hosts), err)
	}
}

func TestSSHHostsUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every file")
	}
	home, sshDir := sshHome(t, map[string]string{"config": "Host x\n"})
	if err := os.Chmod(filepath.Join(sshDir, "config"), 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readSSHHosts(home); err == nil {
		t.Fatal("unreadable config gave no error")
	}
}

func TestGlobMatch(t *testing.T) {
	cases := []struct {
		pattern, s string
		want       bool
	}{
		{"*", "", true}, {"a*", "abc", true}, {"*c", "abc", true}, {"a?c", "abc", true},
		{"a?c", "ac", false}, {"*.example.*", "x.example.org", true}, {"a*b*c", "aXbYc", true},
		{"a*b*c", "aXbY", false}, {strings.Repeat("*a", 30) + "b", strings.Repeat("a", 200), false},
	}
	for _, c := range cases {
		if got := globMatch(c.pattern, c.s); got != c.want {
			t.Errorf("globMatch(%q, %q) = %v", c.pattern, c.s, got)
		}
	}
}

// The command reads $HOME's config; its result lands on the model through Update, an older
// read's result is dropped and the same error is reported once.
func TestSSHHostsMsgThroughUpdate(t *testing.T) {
	_, sshDir := sshHome(t, map[string]string{"config": "Host one -bad\nInclude fifo\n"})
	if err := unix.Mkfifo(filepath.Join(sshDir, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := newModel(t.TempDir(), t.TempDir())
	stale := m.loadSSHHosts()
	m = send(t, m, m.loadSSHHosts()())
	if got := hostNames(m.sshHosts); !reflect.DeepEqual(got, []string{"one"}) || m.sshDropped != 1 {
		t.Fatalf("hosts %v dropped %d", got, m.sshDropped)
	}
	if len(m.errLog) != 1 {
		t.Fatalf("error not reported once: %+v", m.errLog)
	}
	m = send(t, m, m.loadSSHHosts()())
	if len(m.errLog) != 1 {
		t.Fatalf("the same error reported again: %+v", m.errLog)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "config"), []byte("Host two\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	m = send(t, m, stale()) // An older read: dropped
	if got := hostNames(m.sshHosts); !reflect.DeepEqual(got, []string{"one"}) {
		t.Fatalf("stale result applied: %v", got)
	}
	m = send(t, m, m.loadSSHHosts()())
	if got := hostNames(m.sshHosts); !reflect.DeepEqual(got, []string{"two"}) || m.sshErr != "" {
		t.Fatalf("hosts %v err %q", got, m.sshErr)
	}
}

// glob(3) never lets a wildcard match a leading dot; filepath.Glob does. Only a pattern
// component that starts with "." itself reaches a dotfile.
func TestSSHHostsIncludeSkipsDotfiles(t *testing.T) {
	home, _ := sshHome(t, map[string]string{
		"config":          "Include d/* */in.conf d/.* ~/.ssh/e/?x\n",
		"d/a":             "Host a\n",
		"d/.hidden":       "Host dot-by-star\n",
		"dir/in.conf":     "Host in-dir\n",
		".hid/in.conf":    "Host in-dot-dir\n",
		"d/.explicit":     "Host explicit\n",
		"e/.x":            "Host dot-by-question\n",
		"e/yx":            "Host yx\n",
		"d/.hidden-other": "Host other-dot\n",
	})
	hosts := readHostsOK(t, home)
	want := []string{"a", "in-dir", "explicit", "dot-by-star", "other-dot", "yx"}
	if got := hostNames(hosts); !reflect.DeepEqual(got, want) {
		t.Fatalf("names %v, want %v", got, want)
	}
}

func TestDotSkipped(t *testing.T) {
	cases := []struct {
		pattern, path string
		want          bool
	}{
		{"/h/.ssh/d/*", "/h/.ssh/d/.x", true},
		{"/h/.ssh/d/*", "/h/.ssh/d/x", false},
		{"/h/.ssh/d/.*", "/h/.ssh/d/.x", false},
		{"/h/.ssh/*/c", "/h/.ssh/.d/c", true},
		{"/h/.ssh/[.]x", "/h/.ssh/.x", true},
		{"/h/.ssh/.x", "/h/.ssh/.x", false},
	}
	for _, c := range cases {
		if got := dotSkipped(c.pattern, c.path); got != c.want {
			t.Errorf("dotSkipped(%q, %q) = %v", c.pattern, c.path, got)
		}
	}
}

func TestSSHHostsIncludeTilde(t *testing.T) {
	home, _ := sshHome(t, map[string]string{
		"config": "Include ~/.ssh/mine ~root/.ssh/config\nHost after\n",
		"mine":   "Host mine\n",
	})
	hosts, _, err := readSSHHosts(home)
	if got := hostNames(hosts); !reflect.DeepEqual(got, []string{"mine", "after"}) {
		t.Fatalf("names %v", got)
	}
	if err == nil || !strings.Contains(err.Error(), "include ~root/.ssh/config: only ~/ is expanded") {
		t.Fatalf("~user not reported: %v", err)
	}
}

// withCap sets *v to n for the test.
func withCap(t *testing.T, v *int, n int) {
	t.Helper()
	old := *v
	*v = n
	t.Cleanup(func() { *v = old })
}

func TestSSHHostsFilesCap(t *testing.T) {
	withCap(t, &sshConfigFiles, 3)
	files := map[string]string{"config": "Include f*\n"}
	for i := 1; i <= 5; i++ {
		files["f"+strconv.Itoa(i)] = "Host h" + strconv.Itoa(i) + "\n"
	}
	home, _ := sshHome(t, files)
	hosts, _, err := readSSHHosts(home)
	if got := hostNames(hosts); !reflect.DeepEqual(got, []string{"h1", "h2"}) {
		t.Fatalf("names %v", got)
	}
	if err == nil || strings.Count(err.Error(), "more than 3 files") != 1 {
		t.Fatalf("file cap not reported once: %v", err)
	}
}

func TestSSHHostsSettingsCap(t *testing.T) {
	withCap(t, &sshSettingsMax, 2)
	home, _ := sshHome(t, map[string]string{"config": "Host a\n User u\n Port 1\n HostName x\nHost b\n"})
	hosts, _, err := readSSHHosts(home)
	if want := []sshHost{{Name: "a", User: "u", Port: "1"}}; !reflect.DeepEqual(hosts, want) {
		t.Fatalf("got %+v, want %+v", hosts, want)
	}
	if err == nil || !strings.Contains(err.Error(), "more than 2 HostName, User and Port lines") {
		t.Fatalf("settings cap not reported: %v", err)
	}
}

func TestSSHHostsPatternsCap(t *testing.T) {
	withCap(t, &sshPatternsMax, 3)
	home, _ := sshHome(t, map[string]string{"config": "Host a b\nHost c d\nHost e\n"})
	hosts, _, err := readSSHHosts(home)
	if got := hostNames(hosts); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Fatalf("names %v", got)
	}
	if err == nil || !strings.Contains(err.Error(), "more than 3 Host patterns") {
		t.Fatalf("patterns cap not reported: %v", err)
	}
}

// Past the match budget no more values are filled in, and it says so.
func TestSSHHostsMatchBudget(t *testing.T) {
	withCap(t, &sshMatchBudget, 40) // "first" against itself costs 36
	home, _ := sshHome(t, map[string]string{"config": "Host first\n User f\nHost second-host-with-a-long-name\n User s\n"})
	hosts, _, err := readSSHHosts(home)
	if got := hostNames(hosts); !reflect.DeepEqual(got, []string{"first", "second-host-with-a-long-name"}) {
		t.Fatalf("names %v", got)
	}
	if hosts[0].User != "f" || hosts[1].User != "" {
		t.Fatalf("values %+v", hosts)
	}
	if err == nil || !strings.Contains(err.Error(), "too many patterns to match") {
		t.Fatalf("budget not reported: %v", err)
	}
}

// Problems past sshErrorsMax are counted, not named.
func TestSSHHostsErrorsCap(t *testing.T) {
	withCap(t, &sshErrorsMax, 2)
	home, _ := sshHome(t, map[string]string{"config": "Host \"1\nHost \"2\nHost \"3\nHost \"4\nHost ok\n"})
	hosts, _, err := readSSHHosts(home)
	if got := hostNames(hosts); !reflect.DeepEqual(got, []string{"ok"}) {
		t.Fatalf("names %v", got)
	}
	if err == nil {
		t.Fatal("no error")
	}
	text := err.Error()
	if strings.Count(text, "unterminated quote") != 2 || !strings.Contains(text, "and 2 more problems") {
		t.Fatalf("error %q", text)
	}
}
