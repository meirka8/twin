package host

import "runtime/debug"

// version is the release's version, set by the linker
// (-X github.com/meirka8/twin/gui/internal/host.version=v1.2.3); empty in any other build.
// .goreleaser.yaml and flake.nix set it.
var version string

// versionLine is what --version prints: "twin-gui" and the version set by the linker, else
// what the toolchain recorded. twin-gui is the main package of the gui module, a module of
// its own inside Twin's repository, so the build info names that module: its version is
// "(devel)" in a build from a checkout, and then the commit the checkout was at says more
// ("devel-0123456789ab", "-dirty" with changes not committed); "devel" with neither.
func versionLine(v string, info *debug.BuildInfo) string {
	return "twin-gui " + versionOf(v, info)
}

func versionOf(v string, info *debug.BuildInfo) string {
	if v != "" {
		return v
	}
	if info == nil {
		return "unknown"
	}
	if mv := info.Main.Version; mv != "" && mv != "(devel)" {
		return mv
	}
	var rev, dirty string
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			if s.Value == "true" {
				dirty = "-dirty"
			}
		}
	}
	if rev == "" {
		return "devel"
	}
	return "devel-" + rev[:min(len(rev), 12)] + dirty
}
