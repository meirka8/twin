package twin

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// Fuzz tests for the parsers of input Twin does not control: a variable, a file from the
// network, a stored name, a program's output. Each has seeds and runs them as plain tests;
// go test -fuzz FuzzName -fuzztime 20s . looks for more. Most targets check only that the
// parser does not panic; FuzzParseSSHTarget and FuzzArchiveSplit also check what the parser
// promises about its result (a target that checks, parts of a path with no ".." in them), and
// FuzzShellWords that a word starts before the cursor. (FuzzEzaTheme is
// in eza_theme_test.go, FuzzQuoteFor in shell_quote_test.go and FuzzDecodeGraphics in
// preview_kitty_decode_test.go.)

func FuzzParseLSColors(f *testing.F) {
	for _, s := range []string{
		"", "di=01;34:ln=01;36:*.tar=01;31", "*.JPG=38;5;208:*.jpg=0:fi=", "rs=0:di=38;2;1;2;3:ex=1;32",
		"*.=1", "=", "::", "di=", "di=999999999999999999999", "*.tar=1;;;", "ln=target", "\x00=\x1b[",
		"di=38;5", "di=48;2;300;1", "ow=34;42:tw=30;42:st=37;44:su=37;41:sg=30;43",
	} {
		f.Add(s)
	}
	files := []file{{Name: "a.tar"}, {Name: "x", IsDir: true}, {Name: "l", IsSymlink: true}, {Name: "run", Mode: 0o755}}
	f.Fuzz(func(t *testing.T, s string) {
		ls := parseLSColors(s)
		for _, fl := range files {
			ls.style(fl)
		}
	})
}

func FuzzParseSSHTarget(f *testing.F) {
	for _, s := range []string{
		"", "host", "user@host", "user@host:22", "host:22/srv", "[::1]:22/srv", "box:docs", "box:/srv",
		"@host", "[::1", "host:99999", "host:0", "-oProxyCommand=x", "ssh://host", "a@b@c:1/x", "host:/a/../b",
		" host ", "h\x00st", "host:\n", "[]:22", "u@[fe80::1%eth0]:2200/home",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		target, dir, err := parseSSHTarget(s)
		if err != nil {
			return
		}
		if err := target.check(); err != nil {
			t.Fatalf("parseSSHTarget(%q) gave a target that does not check: %v", s, err)
		}
		if strings.HasPrefix(target.host, "-") {
			t.Fatalf("parseSSHTarget(%q): host %q could be taken for an ssh option", s, target.host)
		}
		_ = target.label()
		_ = dir
	})
}

func FuzzSSHConfigLine(f *testing.F) {
	for _, s := range []string{
		"", "Host a b c", "Host *.example.com !bad", "  HostName=1.2.3.4", "Include ~/.ssh/conf.d/*",
		`Host "quoted name" other`, `Host "unterminated`, "Host a # comment", "Port\t22", "=", "Host\\", "Match host x",
		"Host a\x00b", "Host !*", "User  =  bob",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		// An empty keyword with arguments ("=0") is a line readSSHHosts ignores.
		_, args, err := splitSSHLine(s)
		if err != nil {
			return
		}
		matchHostPatterns("host.example.com", args)
		_ = globMatch(s, "host.example.com")
		if _, err := splitSSHArgs(s); err != nil {
			return
		}
	})
}

func FuzzParseMenuCommand(f *testing.F) {
	for _, s := range []string{
		"", "echo %f", "echo %%", "echo %", "echo '%f'", `echo "%s"`, "echo $%f", "echo \\%f", "x=%f y",
		"echo ${%f}", "a[%f]=1", "echo %f | sh", "echo %f; rm -rf %d", "echo # %f", "echo `%f`", "echo $(%f)",
		"echo %x", "echo %F %S %D %n", "sh <<EOF\n%f\nEOF", "echo %f &&", "\x00%f",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		parts, err := parseMenuCommand(s)
		if err != nil {
			return
		}
		for _, p := range parts {
			if p.text != "" && strings.Contains(p.text, "\x00") && !strings.Contains(s, "\x00") {
				t.Fatalf("parseMenuCommand(%q) made a NUL", s)
			}
		}
	})
}

func FuzzArchiveSplit(f *testing.F) {
	for _, s := range []string{
		"", "a", "a/b/c", "/abs/path", "./a", "a/./b", "a/../b", "../../etc/passwd", `a\b\c`, "a//b/", "/", ".", "..",
		"a\x00b", "dir/", "...", "a/b/..", "\xff\xfe", strings.Repeat("a/", 1000),
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		for _, format := range []archiveFormat{zipArchive, tarArchive} {
			ix := newArchiveIndex(format, uncompressed, 0)
			parts, ok := ix.split(s)
			if !ok {
				if len(parts) > 0 {
					t.Fatalf("split(%q) left out but gave %q", s, parts)
				}
				continue
			}
			for _, p := range parts {
				if p == "" || p == "." || p == ".." || strings.ContainsAny(p, "/\x00") || (format == zipArchive && strings.Contains(p, `\`)) {
					t.Fatalf("split(%q) gave the part %q", s, p)
				}
			}
		}
	})
}

func FuzzParseGitStatus(f *testing.F) {
	for _, s := range []string{
		"", "# branch.oid abc\x00# branch.head main\x00# branch.ab +1 -2\x00",
		"1 .M N... 100644 100644 100644 a b file.go\x00", "2 R. N... 100644 100644 100644 a b R100 new\x00old\x00",
		"u UU N... 1 2 3 4 a b c f\x00", "? untracked file\x00", "! ignored\x00", "1 .M", "2 R. N...\x00", "# branch.ab x y\x00",
		"1 XY\x00\x00", "? \xff\x00",
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		st, err := parseGitStatus(b)
		if err != nil {
			return
		}
		st.marks("", []string{"file.go", "untracked file", "a", "\xff"})
		st.marks("sub", []string{"x"})
	})
}

func FuzzShellWords(f *testing.F) {
	for _, s := range hostileWords {
		f.Add(s, 0)
		f.Add("cd "+s+" && ls "+s, len(s)+3)
	}
	for _, s := range []string{"", "echo 'a b", `echo "a\`, "echo $'a\\x", "ls `pwd", "a|b", "x ;", "cat <<< 'q"} {
		f.Add(s, len(s))
	}
	f.Fuzz(func(t *testing.T, line string, cursor int) {
		if cursor < 0 {
			cursor = -cursor
			if cursor < 0 { // The minimum int
				cursor = 0
			}
		}
		runes := utf8.RuneCountInString(line)
		if cursor > runes {
			cursor %= runes + 1
		}
		for _, k := range allKinds {
			q := shellQuoter{kind: k}
			start, ok := q.wordAt(line, cursor)
			if ok {
				if start < 0 || start > cursor {
					t.Fatalf("%v wordAt(%q, %d) = %d, outside the line before the cursor", k, line, cursor, start)
				}
				rs := []rune(line)
				q.unquote(string(rs[start:cursor]))
			}
			q.unquote(line)
			q.bareAt(line, cursor)
			_, _, _ = q.insertionAt(line, cursor)
		}
	})
}
