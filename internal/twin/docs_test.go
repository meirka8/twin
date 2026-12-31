package twin

import (
	"flag"
	"os"
	"slices"
	"strings"
	"testing"
)

// updating reports whether the tests run with -update, which rewrites generated files: the
// shortcut table here and the golden snapshots (golden_test.go). The flag is the one
// x/exp/golden defines, since a test binary can define it only once.
func updating() bool {
	f := flag.Lookup("update")
	return f != nil && f.Value.String() == "true"
}

// The shortcut table in DOCUMENTATION.md is generated from defaultActions and sits between
// these markers. TestDocumentationShortcutTable fails when it is out of date, and rewrites
// it when run with -update.
const (
	shortcutsStart = "<!-- shortcuts: generated from actions.go by `go test ./internal/twin -run TestDocumentationShortcutTable -update` -->\n"
	shortcutsEnd   = "<!-- end of shortcuts -->\n"
)

// isFKey reports whether key is a function key: "f1" to "f63".
func isFKey(key string) bool {
	return len(key) > 1 && key[0] == 'f' && strings.Trim(key[1:], "0123456789") == ""
}

// shortcutTable renders actions as a Markdown table: the keys of each, its F-keys, the
// keys of each preset other than twin where they differ from twin's ("none" when the
// preset leaves it none), what it does and its name in the config.
func shortcutTable(t *testing.T, actions []action) string {
	t.Helper()
	presets := make(map[string]map[string][]string)
	for _, name := range presetNames[1:] {
		a, err := config{Keymap: keymapConfig{Preset: name}}.actions()
		if err != nil {
			t.Fatalf("preset %s: %v", name, err)
		}
		presets[name] = make(map[string][]string, len(a))
		for _, x := range a {
			presets[name][x.name] = x.keys
		}
	}
	var s strings.Builder
	row := func(cells ...string) {
		s.WriteString("|")
		for _, c := range cells {
			if c != "" {
				s.WriteString(" " + c)
			}
			s.WriteString(" |")
		}
		s.WriteString("\n")
	}
	labels := func(keys []string) string {
		l := make([]string, len(keys))
		for i, k := range keys {
			l[i] = "`" + keyLabel(k) + "`"
		}
		return strings.Join(l, " ")
	}
	head, rule := []string{"Key", "F-key"}, []string{"---", "---"}
	for _, name := range presetNames[1:] {
		head, rule = append(head, name), append(rule, "---")
	}
	row(append(head, "Action", "Name")...)
	row(append(rule, "---", "---")...)
	for _, a := range actions {
		var keys, fKeys []string
		for _, k := range a.keys {
			if isFKey(k) {
				fKeys = append(fKeys, k)
			} else {
				keys = append(keys, k)
			}
		}
		cells := []string{labels(keys), labels(fKeys)}
		for _, name := range presetNames[1:] {
			switch pk := presets[name][a.name]; {
			case slices.Equal(pk, a.keys):
				cells = append(cells, "")
			case len(pk) == 0:
				cells = append(cells, "none")
			default:
				cells = append(cells, labels(pk))
			}
		}
		row(append(cells, a.help, "`"+a.name+"`")...)
	}
	return s.String()
}

func TestDocumentationShortcutTable(t *testing.T) {
	doc, err := os.ReadFile(atRoot("DOCUMENTATION.md"))
	if err != nil {
		t.Fatal(err)
	}
	before, rest, foundStart := strings.Cut(string(doc), shortcutsStart)
	table, after, foundEnd := strings.Cut(rest, shortcutsEnd)
	if !foundStart || !foundEnd {
		t.Fatalf("DOCUMENTATION.md lacks the lines %q and %q around its shortcut table", shortcutsStart, shortcutsEnd)
	}

	want := shortcutTable(t, defaultActions())
	switch {
	case table == want:
	case updating():
		if err := os.WriteFile(atRoot("DOCUMENTATION.md"), []byte(before+shortcutsStart+want+shortcutsEnd+after), 0o644); err != nil {
			t.Fatal(err)
		}
	default:
		t.Errorf("the shortcut table in DOCUMENTATION.md is out of date with actions.go; "+
			"go test -run %s -update rewrites it. It should be:\n%s", t.Name(), want)
	}
}
