package main

// --shell-init SHELL prints a shell function, tw, that runs Twin and then changes the shell's
// directory to the one Twin was in when it ended (cwdfile.go writes it).
//
// Rules:
//   - The scripts are constants: nothing of the environment, the user or a path goes in, so
//     what `eval "$(twin-fm --shell-init bash)"` runs is always this text.
//   - The directory is data, never code: it is read whole into a variable (a trailing
//     newline kept: the `printf x` guard in sh, `string collect -N` in fish), never evaluated,
//     and used only quoted, and only when it is absolute (so no `-`, no CDPATH) and a
//     directory.
//   - The temporary file is made by mktemp (0600, a new name) and removed whatever Twin did;
//     tw returns Twin's exit status, and nothing in it fails under `set -e` between mktemp
//     and rm. If the shell itself is killed while Twin runs (its terminal closed), the empty
//     temporary file stays: a trap would replace the user's own (bash has no local traps).
//   - The user's aliases and functions do not change what runs: `function tw` (an alias tw
//     is not expanded in it), `command` and `builtin` in front of every program and builtin,
//     every literal word quoted (a zsh global alias expands an unquoted word anywhere) and
//     variables with names no one uses. fish has no aliases, and test and string cannot be
//     functions there; its cd is called as is, as zoxide-like wrappers of it expect, with an
//     absolute path and no `--`.

import "fmt"

// shellInitSh is the function for bash and zsh, which run it alike.
const shellInitSh = `function tw {
    local '__tw_f' '__tw_d' '__tw_s'
    __tw_f=$(command mktemp "${TMPDIR:-/tmp}/twin-cwd.XXXXXXXXXX") || return 1
    __tw_s=0
    command twin-fm '--cwd-file' "$__tw_f" "$@" || __tw_s=$?
    __tw_d=$(command cat '--' "$__tw_f"; builtin printf '%s' 'x')
    __tw_d=${__tw_d%x}
    command rm '-f' '--' "$__tw_f" || builtin true
    case $__tw_d in
    '/'*) if builtin test '-d' "$__tw_d"; then builtin cd '--' "$__tw_d" || builtin true; fi ;;
    esac
    return "$__tw_s"
}
`

// shellInitFish is the function for fish.
const shellInitFish = `function tw --description 'Run Twin, then change to the directory it was in'
    set -l __tw_tmp /tmp
    if set -q TMPDIR; and builtin test -n "$TMPDIR"
        set __tw_tmp $TMPDIR
    end
    set -l __tw_f (command mktemp "$__tw_tmp/twin-cwd.XXXXXXXXXX"); or return 1
    command twin-fm '--cwd-file' "$__tw_f" $argv
    set -l __tw_s $status
    set -l __tw_d (command cat '--' "$__tw_f" | builtin string collect -N)
    command rm '-f' '--' "$__tw_f"
    if builtin string match -q -- '/*' "$__tw_d"; and builtin test -d "$__tw_d"
        cd "$__tw_d"
    end
    return $__tw_s
end
`

// shellInit returns the function for shell.
func shellInit(shell string) (string, error) {
	switch shell {
	case "bash", "zsh":
		return shellInitSh, nil
	case "fish":
		return shellInitFish, nil
	}
	return "", fmt.Errorf("--shell-init: unknown shell %q; use bash, zsh or fish", shell)
}
