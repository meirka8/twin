package main

import (
	"fmt"
	"slices"
	"strings"
)

// Icons are Nerd Font glyphs in front of names, by what an entry is: its kind, its name,
// its extension. Each is a single cell wide (the Nerd Font symbols are in the Private Use
// Area, which terminals draw one cell wide), followed by a space: a terminal that draws
// the glyph wider lets it run into that space. "none" is the ASCII mode: names alone.

// iconModes are the values of [view] icons. auto shows icons on a terminal known to come
// with Nerd Font symbols (see nerdFontTerminal), nerd always, none never.
var iconModes = []string{"auto", "nerd", "none"}

// iconWidth is the room an icon takes in front of a name: the glyph and a space.
const iconWidth = 2

// The glyphs, by Nerd Font name.
const (
	iconFolder       = "\uf07b" // nf-fa-folder
	iconFolderGit    = "\ue5fb" // nf-custom-folder_git
	iconFolderConfig = "\ue5fc" // nf-custom-folder_config
	iconFolderNPM    = "\ue5fa" // nf-custom-folder_npm
	iconFolderLink   = "\uf482" // nf-oct-file_symlink_directory
	iconLink         = "\uf481" // nf-oct-file_symlink_file
	iconLinkBroken   = "\uf127" // nf-fa-chain_broken
	iconFile         = "\uf15b" // nf-fa-file
	iconText         = "\uf0f6" // nf-fa-file_text_o
	iconBinary       = "\ueae8" // nf-cod-file_binary: an executable
	iconShell        = "\uf489" // nf-oct-terminal
	iconGo           = "\ue627" // nf-seti-go
	iconRust         = "\ue7a8" // nf-dev-rust
	iconPython       = "\ue606" // nf-seti-python
	iconJS           = "\ue74e" // nf-dev-javascript_alt
	iconTS           = "\ue628" // nf-seti-typescript
	iconMarkdown     = "\uf48a" // nf-oct-markdown
	iconJSON         = "\ue60b" // nf-seti-json
	iconConfig       = "\ue615" // nf-seti-config: YAML, TOML, INI
	iconC            = "\ue61e" // nf-custom-c
	iconCPP          = "\ue61d" // nf-custom-cpp
	iconHeader       = "\uf0fd" // nf-fa-h_square
	iconJava         = "\ue738" // nf-dev-java
	iconRuby         = "\ue739" // nf-dev-ruby
	iconLua          = "\ue620" // nf-seti-lua
	iconPHP          = "\ue73d" // nf-dev-php
	iconHTML         = "\uf13b" // nf-fa-html5
	iconCSS          = "\ue749" // nf-dev-css3
	iconVim          = "\ue62b" // nf-custom-vim
	iconDatabase     = "\uf1c0" // nf-fa-database
	iconImage        = "\uf1c5" // nf-fa-file_image_o
	iconAudio        = "\uf1c7" // nf-fa-file_audio_o
	iconVideo        = "\uf1c8" // nf-fa-file_video_o
	iconArchive      = "\uf410" // nf-oct-file_zip
	iconPDF          = "\uf1c1" // nf-fa-file_pdf_o
	iconWord         = "\uf1c2" // nf-fa-file_word_o
	iconSheet        = "\uf1c3" // nf-fa-file_excel_o
	iconSlides       = "\uf1c4" // nf-fa-file_powerpoint_o
	iconGit          = "\uf1d3" // nf-fa-git
	iconMake         = "\ue779" // nf-seti-makefile
	iconDocker       = "\uf308" // nf-linux-docker
	iconLicense      = "\uf02d" // nf-fa-book
	iconReadme       = "\uf05a" // nf-fa-info_circle
	iconLock         = "\uf023" // nf-fa-lock
	iconKey          = "\uf084" // nf-fa-key
	iconFont         = "\uf031" // nf-fa-font
	iconDiff         = "\uf440" // nf-oct-diff
)

// dirIcons are the icons of directories by name, lower case.
var dirIcons = map[string]string{
	".git":         iconFolderGit,
	".config":      iconFolderConfig,
	"node_modules": iconFolderNPM,
}

// nameIcons are the icons of files by their whole name, lower case. They come before
// their extensions: go.mod is Go, package-lock.json a lock file.
var nameIcons = map[string]string{
	"makefile": iconMake, "gnumakefile": iconMake, "cmakelists.txt": iconMake, "justfile": iconMake,
	"dockerfile": iconDocker, "containerfile": iconDocker, ".dockerignore": iconDocker,
	"docker-compose.yml": iconDocker, "docker-compose.yaml": iconDocker, "compose.yml": iconDocker, "compose.yaml": iconDocker,
	".gitignore": iconGit, ".gitattributes": iconGit, ".gitmodules": iconGit, ".gitconfig": iconGit, ".git": iconGit,
	"go.mod": iconGo, "go.sum": iconLock, "go.work": iconGo, "go.work.sum": iconLock,
	"cargo.lock": iconLock, "package-lock.json": iconLock, "yarn.lock": iconLock, "pnpm-lock.yaml": iconLock,
	"poetry.lock": iconLock, "gemfile.lock": iconLock, "composer.lock": iconLock, "flake.lock": iconLock, "uv.lock": iconLock,
	"cargo.toml": iconRust, "gemfile": iconRuby, "rakefile": iconRuby,
	".bashrc": iconShell, ".zshrc": iconShell, ".profile": iconShell, ".bash_profile": iconShell,
	".vimrc": iconVim, ".env": iconConfig, ".editorconfig": iconConfig,
	"id_rsa": iconKey, "id_ed25519": iconKey, "authorized_keys": iconKey, "known_hosts": iconKey,
}

// stemIcons are the icons of files by their name before the first dot, lower case:
// README, README.md and readme.txt alike.
var stemIcons = map[string]string{
	"readme": iconReadme, "license": iconLicense, "licence": iconLicense, "copying": iconLicense,
	"makefile": iconMake, "dockerfile": iconDocker, "containerfile": iconDocker,
}

// extIcons are the icons of files by extension, lower case and without the dot.
var extIcons = func() map[string]string {
	m := make(map[string]string)
	for icon, exts := range map[string]string{
		iconGo:       "go",
		iconRust:     "rs",
		iconPython:   "py pyc pyi pyw ipynb",
		iconJS:       "js mjs cjs jsx",
		iconTS:       "ts mts cts tsx",
		iconMarkdown: "md markdown mdx rst",
		iconJSON:     "json jsonc json5",
		iconConfig:   "yaml yml toml ini cfg conf env properties",
		iconShell:    "sh bash zsh fish ksh csh nu ps1 bat cmd",
		iconC:        "c",
		iconHeader:   "h hh hpp hxx",
		iconCPP:      "cpp cc cxx c++",
		iconJava:     "java jar class kt kts scala",
		iconRuby:     "rb",
		iconLua:      "lua",
		iconPHP:      "php",
		iconHTML:     "html htm xhtml",
		iconCSS:      "css scss sass less",
		iconVim:      "vim",
		iconDatabase: "sql sqlite sqlite3 db",
		iconImage:    "png jpg jpeg gif bmp webp svg ico tif tiff heic avif xcf psd raw",
		iconAudio:    "mp3 flac ogg opus wav m4a aac wma mid midi",
		iconVideo:    "mp4 mkv webm avi mov wmv m4v mpg mpeg flv",
		iconArchive:  "zip tar gz tgz bz2 tbz2 xz txz zst tzst 7z rar lz lzma lz4 z cab deb rpm apk iso dmg",
		iconPDF:      "pdf",
		iconWord:     "doc docx odt rtf",
		iconSheet:    "xls xlsx ods csv tsv",
		iconSlides:   "ppt pptx odp",
		iconText:     "txt log nfo",
		iconLock:     "lock",
		iconKey:      "pem crt cer key pub asc gpg sig",
		iconFont:     "ttf otf woff woff2",
		iconDiff:     "diff patch",
		iconMake:     "mk mak cmake",
		iconDocker:   "dockerfile",
		iconGit:      "gitignore gitattributes",
	} {
		for ext := range strings.FieldsSeq(exts) {
			if _, twice := m[ext]; twice {
				panic(fmt.Sprintf("icons: .%s has two icons", ext))
			}
			m[ext] = icon
		}
	}
	return m
}()

// iconOf returns the icon of f: by its kind for a directory or a link, then by its name,
// its extension, and whether it can be run.
func iconOf(f file) string {
	if c := perfHooks.Load(); c != nil {
		c.icons.Add(1)
	}
	lower := strings.ToLower(f.Name)
	switch {
	case f.IsParent:
		return iconFolder
	case f.BrokenLink:
		return iconLinkBroken
	case f.IsSymlink && f.IsDir:
		return iconFolderLink
	case f.IsSymlink:
		return iconLink
	case f.IsDir:
		if icon, ok := dirIcons[lower]; ok {
			return icon
		}
		return iconFolder
	}
	if icon, ok := nameIcons[lower]; ok {
		return icon
	}
	if stem, _, _ := strings.Cut(lower, "."); stem != "" {
		if icon, ok := stemIcons[stem]; ok {
			return icon
		}
	}
	if i := strings.LastIndexByte(lower, '.'); i > 0 && i < len(lower)-1 {
		if icon, ok := extIcons[lower[i+1:]]; ok {
			return icon
		}
	}
	if f.Mode.IsRegular() && f.Mode&0o111 != 0 {
		return iconBinary
	}
	return iconFile
}

// nerdFontTerminal reports whether the terminal, as the environment describes it through
// getenv, comes with the Nerd Font symbols, so icons draw without a patched font: kitty,
// WezTerm and Ghostty all bundle them. Their own variables survive in tmux and screen
// sessions started inside them.
func nerdFontTerminal(getenv func(string) string) bool {
	term, program := getenv("TERM"), strings.ToLower(getenv("TERM_PROGRAM"))
	return slices.Contains([]string{"xterm-kitty", "xterm-ghostty", "wezterm"}, term) ||
		slices.Contains([]string{"wezterm", "ghostty", "kitty"}, program) ||
		getenv("KITTY_WINDOW_ID") != "" || getenv("WEZTERM_PANE") != "" || getenv("GHOSTTY_RESOURCES_DIR") != ""
}

// showIcons reports whether the panes draw icons: the [view] icons setting, with auto
// following what is known of the terminal.
func (m *model) showIcons() bool {
	switch m.cfg.View.Icons {
	case "nerd":
		return true
	case "none":
		return false
	}
	return m.env.nerdFont
}
