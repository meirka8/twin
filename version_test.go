package main

import (
	"runtime/debug"
	"testing"
)

func TestVersionString(t *testing.T) {
	setting := func(k, v string) debug.BuildSetting { return debug.BuildSetting{Key: k, Value: v} }
	tests := []struct {
		name string
		v    string
		info *debug.BuildInfo
		want string
	}{
		{"linker wins", "v0.2.0", &debug.BuildInfo{Main: debug.Module{Version: "v9"}}, "v0.2.0"},
		{"module version", "", &debug.BuildInfo{Main: debug.Module{Version: "v0.2.1"}}, "v0.2.1"},
		{"revision", "", &debug.BuildInfo{Main: debug.Module{Version: "(devel)"},
			Settings: []debug.BuildSetting{setting("vcs.revision", "0123456789abcdef"), setting("vcs.modified", "true")}},
			"devel-0123456789ab-dirty"},
		{"clean revision", "", &debug.BuildInfo{Settings: []debug.BuildSetting{setting("vcs.revision", "abc")}}, "devel-abc"},
		{"nothing known", "", &debug.BuildInfo{}, "devel"},
		{"no build info", "", nil, "unknown"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := versionString(tt.v, tt.info); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestVersionLine(t *testing.T) {
	if got := versionLine("v1.0.0", nil); got != "twin-fm v1.0.0" {
		t.Errorf("got %q", got)
	}
}
