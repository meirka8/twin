package host

import (
	"strings"

	"github.com/go-gui-org/go-gui/gui"
)

// The fonts text is drawn in: the main one, and the one a cluster it lacks is drawn in.
//
// go-glyph (v1.31.0) finds fonts by itself, with no fontconfig: it walks the font folders
// once (discover_linux.go) and, for a cluster the font lacks, takes the first installed
// font that has it, in the order of its tiers (colour emoji, emoji, CJK, "script"
// families, everything else; context_puregoft.go, fontScan.record) and, within a tier, of
// the walk, which is the files' names. A family is a "script" one when its name holds
// "hebrew", "arabic" and the like (scriptFamilyNeedles), so on a machine with the Noto
// fonts a Hebrew letter that DejaVu Sans Mono lacks is drawn by "Noto Rashi Hebrew":
// NotoRashiHebrew sorts before NotoSansHebrew, and the whole tier before DejaVu Sans. It
// has no setting for the order and no list of families to prefer: a text's style names
// one family (gui.TextStyle.Family), and that is all a caller says.
//
// The grid draws every cluster by itself (render.go), so the family is chosen here, a
// cluster at a time, and go-glyph's own choice is only the last resort:
//
//   - A cluster the main font has is drawn in it. So is a Nerd Font icon (a private-use
//     character): a text font may hold anything there, and go-glyph ranks the icon fonts.
//   - Any other cluster is drawn in the first family of the list that has it: the
//     config's [gui] fallback_fonts, then fallbackFamilies, plain faces of many scripts,
//     the monospace ones first since they fill a cell as the main font does. Only the
//     families installed are in the list (the backend's own catalogue: no fontconfig).
//   - A cluster none of them has is left to go-glyph: emoji in colour, CJK, and whatever
//     script the list has no face for. A cluster of two cells (an ideograph, an emoji) is
//     only looked for in the config's families: the built-in ones have none, and a
//     folder of names in Chinese would ask each of them about every character.
//
// "Has it" is asked of go-glyph itself, once a cluster (the renderer remembers): the
// cluster is laid out in the family, and the family has it when every glyph came from
// the family's own file (glyph.Item.FontPath) and none is the missing-glyph box. Nothing
// here lays text out: a cluster drawn in a fallback family goes at its own cell like any
// other, fitted to it (renderer.place), with its baseline on the row's.

// pointPx is a point (1/72 inch) in logical pixels, of which there are 96 to the inch:
// what [gui] font_size counts in, as terminal emulators do.
const pointPx = 4.0 / 3

// fallbackFamilies are the families tried, in this order, for a cluster the main font
// lacks, after the config's own: the usual monospace faces first, then plain sans-serif
// ones that cover many scripts between them (Hebrew, Arabic, Greek, Cyrillic, Armenian,
// Georgian, Thai). All of them are plain text faces: no Rashi, cursive or display face.
var fallbackFamilies = []string{
	"DejaVu Sans Mono", "Liberation Mono", "Cousine", "Noto Sans Mono",
	"DejaVu Sans", "Noto Sans", "Noto Sans Hebrew", "Noto Sans Arabic", "Noto Sans Thai",
	"Liberation Sans", "Arimo", "FreeMono", "FreeSans",
}

// genericFamilies are the names go-glyph resolves itself to a family that is installed.
var genericFamilies = []string{"monospace", "mono", "sans", "sans-serif", "serif", "system"}

// font is what text is measured and drawn in: a family as go-glyph knows it, and a size
// in logical pixels.
type font struct {
	family string
	size   float32
}

// defaultFont is the font without a [gui] font or font_size.
var defaultFont = font{family: fontFamily, size: fontSize}

// style is the style of text in f before its colour and attributes.
func (f font) style() gui.TextStyle { return gui.TextStyle{Family: f.family, Size: f.size} }

// catalogue is the families installed, by their name in lower case. A nil one knows
// nothing (no backend yet): every name is taken as it is written.
type catalogue map[string]string

// newCatalogue is the catalogue of names, the families as the backend lists them.
func newCatalogue(names []string) catalogue {
	if len(names) == 0 {
		return nil
	}
	c := make(catalogue, len(names))
	for _, n := range names {
		c[strings.ToLower(n)] = n
	}
	return c
}

// family is name as go-glyph knows it, which is exact about case, and whether it is
// installed. A generic name is, whatever it resolves to.
func (c catalogue) family(name string) (string, bool) {
	switch {
	case c == nil:
		return name, true
	case isGeneric(name):
		return strings.ToLower(name), true
	}
	n, ok := c[strings.ToLower(name)]
	return n, ok
}

func isGeneric(name string) bool {
	for _, g := range genericFamilies {
		if strings.EqualFold(name, g) {
			return true
		}
	}
	return false
}

// fontsOf is the font the look asks for and the families to fall back on, of those
// installed: the look's own, of which there are own, then fallbackFamilies, each once
// and without the main one. missing are the families the look names that are not
// installed. (A generic name counts as installed, here and as the main font: go-glyph
// resolves it; newFaces leaves out what resolves to the main font's own file.)
func fontsOf(l lookFont, c catalogue) (f font, fallback []string, own int, missing []string) {
	f = defaultFont
	if l.size > 0 {
		f.size = l.size * pointPx
	}
	if l.family != "" {
		if name, ok := c.family(l.family); ok {
			f.family = name
		} else {
			missing = append(missing, l.family)
		}
	}
	seen := map[string]bool{strings.ToLower(f.family): true}
	add := func(name string, said bool) {
		n, ok := c.family(name)
		switch {
		case !ok && said:
			missing = append(missing, name)
		case ok && !seen[strings.ToLower(n)]:
			seen[strings.ToLower(n)] = true
			fallback = append(fallback, n)
		}
	}
	for _, name := range l.fallback {
		add(name, true)
	}
	own = len(fallback)
	if c != nil { // With no catalogue nothing is known to be installed
		for _, name := range fallbackFamilies {
			add(name, false)
		}
	}
	return f, fallback, own, missing
}

// lookFont is the font settings of a look: twin.Look's, in the units the config writes.
type lookFont struct {
	family   string
	size     float32 // In points, 0 for the default
	fallback []string
}

// equal reports whether l and o ask for the same fonts.
func (l lookFont) equal(o lookFont) bool {
	if l.family != o.family || l.size != o.size || len(l.fallback) != len(o.fallback) {
		return false
	}
	for i := range l.fallback {
		if l.fallback[i] != o.fallback[i] {
			return false
		}
	}
	return true
}

// faces chooses the family a cluster is drawn in: see the top of the file. It belongs to
// the window's thread.
type faces struct {
	tm       gui.TextMeasurer
	main     font
	fallback []string           // The families to try, in order
	own      int                // How many of them, the first, are the config's
	file     map[string]string  // The file of a family's own face, "" for one that has none
	ascent   map[string]float32 // The ascent of a family at the main font's size
}

// newFaces chooses among fallback, whose first own families are the config's, for text
// main lacks; nil with no measurer or no family to choose from, and then every cluster
// is go-glyph's. A family that is the main font under another name ("monospace" is
// DejaVu Sans Mono where that is installed) is left out.
func newFaces(tm gui.TextMeasurer, main font, fallback []string, own int) *faces {
	if tm == nil || len(fallback) == 0 {
		return nil
	}
	f := &faces{tm: tm, main: main, file: map[string]string{}, ascent: map[string]float32{}}
	mainFile := f.fileOf(main.family)
	for i, fam := range fallback {
		if file := f.fileOf(fam); file == "" || file == mainFile {
			continue
		}
		f.fallback = append(f.fallback, fam)
		if i < own {
			f.own++
		}
	}
	if len(f.fallback) == 0 {
		return nil
	}
	return f
}

// family is the family text, of one cell or of two (wide), is drawn in when it is not
// the main font's, and that family's ascent at the main font's size; "" leaves the
// cluster to the main font and to go-glyph.
func (f *faces) family(text string, wide bool) (string, float32) {
	if f == nil {
		return "", 0
	}
	list := f.fallback
	if wide {
		list = list[:f.own]
	}
	if len(list) == 0 || privateUse(text) || f.has(f.main.family, text) {
		return "", 0
	}
	for _, fam := range list {
		if f.has(fam, text) {
			asc, ok := f.ascent[fam]
			if !ok {
				asc = f.tm.FontAscent(gui.TextStyle{Family: fam, Size: f.main.size})
				f.ascent[fam] = asc
			}
			return fam, asc
		}
	}
	return "", 0
}

// has reports whether family draws text all by itself: every glyph of text laid out in
// it comes from the family's own file, and none is the font's missing-glyph box.
func (f *faces) has(family, text string) bool {
	own := f.fileOf(family)
	if own == "" {
		return false
	}
	l, err := f.tm.LayoutText(text, gui.TextStyle{Family: family, Size: f.main.size}, 0)
	if err != nil || len(l.Items) == 0 {
		return false
	}
	for i := range l.Items {
		it := &l.Items[i]
		if it.FontPath != own {
			return false
		}
		for j := it.GlyphStart; j < it.GlyphStart+it.GlyphCount && j < len(l.Glyphs); j++ {
			if g := &l.Glyphs[max(j, 0)]; g.Shaped && g.GlyphID == 0 {
				return false
			}
		}
	}
	return true
}

// fileOf is the file of family's own regular face: the one a space is drawn from, which
// every text font has.
func (f *faces) fileOf(family string) string {
	if path, ok := f.file[family]; ok {
		return path
	}
	path := ""
	if l, err := f.tm.LayoutText(" ", gui.TextStyle{Family: family, Size: f.main.size}, 0); err == nil && len(l.Items) > 0 {
		path = l.Items[0].FontPath
	}
	f.file[family] = path
	return path
}

// privateUse reports whether text starts with a private-use character: a Nerd Font icon.
func privateUse(text string) bool {
	for _, r := range text {
		return r >= 0xe000 && r <= 0xf8ff || r >= 0xf0000 && r <= 0xffffd || r >= 0x100000 && r <= 0x10fffd
	}
	return false
}
