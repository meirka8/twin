package cellgrid

import (
	"strings"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/parser"
)

const (
	// MaxCells is the most cells a grid has. A larger size asked for is cut, the width
	// first and then the height: Grid.Width and Grid.Height say what was made.
	MaxCells = 1 << 20
	// bytesPerCell and bytesSlack bound the part of a frame Parse reads, by the grid's
	// size: a cell with every attribute and three 24-bit colours takes some 80 bytes of
	// SGR, its reset and its cluster.
	bytesPerCell = 256
	bytesSlack   = 4096
	// maxJoined is the longest a cell's text gets by clusters of no width joining it. A
	// cluster as the frame has it in one piece is kept whole, whatever its length.
	maxJoined = 256
	// maxParams is the most parameters read of one SGR sequence; lipgloss writes 20 at most.
	maxParams = 32
	// maxParam is where a parameter's value stops growing.
	maxParam = 1 << 15
	// placeholder is U+10EEEE, the Kitty graphics placeholder, in UTF-8.
	placeholder = "\U0010EEEE"
)

// Parse is the frame as a grid of w×h cells: see the package comment for the rules. A
// size below 0 counts as 0, and one over MaxCells cells is cut to it.
func Parse(frame string, w, h int) *Grid {
	g := new(Grid)
	ParseInto(g, frame, w, h)
	return g
}

// ParseInto is Parse into g, whose memory it uses again when it is large enough: for a
// host that parses frame after frame. The rows of g handed out before are no longer valid.
// The cells' Text are parts of frame, which stays alive as long as they do.
func ParseInto(g *Grid, frame string, w, h int) {
	w, h = clampSize(w, h)
	n := w * h
	if cap(g.cells) < n {
		g.cells = make([]Cell, n)
	} else if n < len(g.cells) {
		clear(g.cells[n:]) // Lets go of the frames those cells' Text were parts of
	}
	g.cells = g.cells[:n]
	g.w, g.h, g.Skipped, g.Truncated = w, h, 0, false
	g.fields, g.rtl, g.visual = g.fields[:0], rtlRows{}, false
	if n == 0 {
		return
	}
	limit := bytesPerCell*n + bytesSlack
	p := reader{frame: frame[:min(len(frame), limit)], cells: g.cells, w: w, h: h, last: -1, lastEnd: -1, fields: g.fields}
	if !p.read() && len(frame) > limit {
		// The limit came before the end of the last row: what the grid would have shown of
		// the rest is not known. A frame that is only taller than the grid is not cut short.
		g.Truncated = true
		p.skipped++
	}
	g.Skipped, g.fields, g.rtl = p.skipped, p.fields, p.rtl
}

// clampSize is the size of the grid made for a w×h asked for.
func clampSize(w, h int) (int, int) {
	w, h = max(w, 0), max(h, 0)
	w = min(w, MaxCells)
	if w > 0 {
		h = min(h, MaxCells/w)
	}
	return w, h
}

// reader is one Parse under way.
type reader struct {
	frame string // What is read of the frame
	cells []Cell
	w, h  int

	row, x  int   // Where the next cluster goes
	cut     bool  // The row is full and something was cut: the rest of the line goes too
	last    int   // The index in cells of the row's last cluster, -1 with none yet
	lastEnd int   // Where that cell's Text ends in frame, -1 when it is not a part of it
	style   Style // What the SGR sequences so far have set
	skipped int

	fields []field // The fields marked so far (bidi.go)
	open   bool    // The last of them has no end yet
	rtl    rtlRows // The rows that may hold right-to-left text
}

// read fills the cells from the frame, line by line: a line feed byte ends a line wherever
// it is, as strings.Split gives lipgloss its lines, and only the style goes on to the next
// one. It reports whether the last row ended by a line feed, so that nothing of the frame
// after what was read could show; false when the rows ended with the frame.
func (p *reader) read() bool {
	for start := 0; ; {
		end := strings.IndexByte(p.frame[start:], '\n')
		if end < 0 {
			p.line(start, len(p.frame))
			p.finish()
			return false
		}
		p.line(start, start+end)
		if !p.newline() {
			return true
		}
		start += end + 1
	}
}

// line fills the row from the line frame[i:end], which has no line feed. It follows
// ansi.StringWidth of that line step by step: the same state table from its ground state,
// and a cluster wherever that function takes one and of the same bytes, the line's end
// being the text's end, so the two agree on every column of every line. What the table
// makes of each byte (parser.Table.Transition):
//
//   - Print, or a UTF-8 lead byte in any state but an OSC or DCS string: a cluster starts.
//   - Dispatch: a sequence ends. A CSI ending in "m" is an SGR, one that ESC [ began and
//     "]" ends an SDS (sds: never one begun by the single byte 0x9B, which no program
//     that marks its text writes); any other is skipped.
//   - Execute: a control character, left out; CAN, SUB and the C1 controls also end a
//     sequence under way.
//   - Clear and Start: a sequence begins or goes on (ESC then "["); Param, Collect, Prefix
//     and Put are its bytes.
//   - Nothing: a byte ignored inside a sequence, or one that is no text outside.
func (p *reader) line(i, end int) {
	const ground = parser.GroundState
	var (
		frame      = p.frame
		state      = ground
		paramStart int  // Where the parameters of the CSI sequence under way start
		st         bool // The ESC before this byte ended a string: "\" only completes its ST
	)
	for i < end {
		c := frame[i]
		// Printable ASCII before another ASCII byte is a cluster by itself, one column wide:
		// no cluster crosses two ASCII characters but CR LF.
		if state == ground && c >= 0x20 && c < 0x7f && (i+1 == end || frame[i+1] < 0x80) {
			p.put(frame[i:i+1], 1, i)
			i++
			continue
		}
		next, action := parser.Table.Transition(state, c)
		wasST := st
		st = false
		if action == parser.PrintAction || next == parser.Utf8State {
			if state != ground {
				p.skipped++ // The sequence under way is cut short
			}
			state = ground
			// To the line's end and no further, as ansi.StringWidth sees the line: a UTF-8
			// sequence cut short there takes the bytes left with it, and must take the same.
			cluster, width := ansi.FirstGraphemeCluster(frame[i:end], ansi.GraphemeWidth)
			if len(cluster) == 0 { // Never, for a string that is not empty
				p.skipped++
				i++
				continue
			}
			if mayBeRTL(cluster) {
				p.rtl.add(p.row)
			}
			p.put(cluster, width, i)
			i += len(cluster)
			continue
		}
		switch action {
		case parser.DispatchAction:
			switch state {
			case parser.CsiEntryState, parser.CsiParamState, parser.CsiIntermediateState:
				switch {
				case c == 'm' && p.sgr(frame[paramStart:i]):
				case c == ']' && paramStart >= 2 && frame[paramStart-2:paramStart] == "\x1b[" && p.sds(frame[paramStart:i]):
				default:
					p.skipped++
				}
			case parser.EscapeState, parser.EscapeIntermediateState:
				if !wasST || c != '\\' || state != parser.EscapeState {
					p.skipped++
				}
			default: // A string (OSC, DCS, SOS, PM, APC) ended by BEL, ST or ESC
				p.skipped++
				st = c == ansi.ESC
			}
		case parser.ExecuteAction:
			// A control character is left out; one that ends a sequence under way (CAN,
			// SUB, a C1 control) counts for both.
			p.skipped++
		case parser.ClearAction, parser.StartAction:
			// ESC or a C1 introducer starts a sequence, over one under way; "[" and the
			// like after ESC go on with it.
			if (c == ansi.ESC || c >= 0x80) && state != ground {
				p.skipped++
			}
			if next == parser.CsiEntryState {
				paramStart = i + 1
			}
		case parser.NoneAction:
			// Ignored inside a sequence that goes on; else a sequence given up, or a byte
			// that is no text.
			if next == ground {
				p.skipped++
			}
		}
		state = next
		i++
	}
	if state != ground {
		p.skipped++ // The line ends inside a sequence
	}
}

// put writes the cluster text, width columns wide, found at frame[off:], into the row.
func (p *reader) put(text string, width, off int) {
	if p.cut {
		return
	}
	if width <= 0 { // No column of its own: it goes with the cluster before it
		if p.last < 0 {
			p.skipped++
			return
		}
		c := &p.cells[p.last]
		switch {
		case len(c.Text)+len(text) > maxJoined:
			p.skipped++ // No cell's text grows without end, nor the work of joining it
		case p.lastEnd == off:
			c.Text = p.frame[off-len(c.Text) : off+len(text)]
			p.lastEnd = off + len(text)
		default: // An escape sequence or a byte left out lay between them
			c.Text += text
			p.lastEnd = -1
		}
		return
	}
	s := p.style
	if width > p.w-p.x {
		// A wide cluster with one column left: that column is a space in the style, as a
		// terminal leaves it, not a hole in a coloured row.
		for ; p.x < p.w; p.x++ {
			p.cells[p.row*p.w+p.x] = Cell{Text: " ", FG: s.FG, BG: s.BG, UL: s.UL, Attrs: s.Attrs, Width: 1}
		}
		p.cut = true
		return
	}
	at := p.row*p.w + p.x
	p.cells[at] = Cell{
		Text: text, FG: s.FG, BG: s.BG, UL: s.UL, Attrs: s.Attrs,
		Width:       uint8(min(width, 255)),
		Placeholder: len(text) >= len(placeholder) && text[:len(placeholder)] == placeholder,
	}
	for k := 1; k < width; k++ {
		p.cells[at+k] = Cell{FG: s.FG, BG: s.BG, UL: s.UL, Attrs: s.Attrs}
	}
	p.last, p.lastEnd = at, off+len(text)
	p.x += width
}

// sds takes the parameters of an SDS sequence, the bytes between "ESC [" and "]": 1 starts
// a field that is read left to right, 2 one read right to left, 0 or nothing ends the
// field under way. False for any other, which is no mark of a field.
func (p *reader) sds(s string) bool {
	switch s {
	case "", "0":
		p.endField()
	case "1", "2":
		p.endField() // Fields do not nest: a start ends the one under way
		p.fields = append(p.fields, field{row: int32(p.row), x0: int32(p.x), rtl: s == "2"})
		p.open = true
	default:
		return false
	}
	return true
}

// endField ends the field under way, if there is one, before the column the next cluster
// goes to. A field of no cell is dropped.
func (p *reader) endField() {
	if !p.open {
		return
	}
	p.open = false
	f := &p.fields[len(p.fields)-1]
	switch f.x1 = int32(p.x); {
	case f.x1 == f.x0:
		p.fields = p.fields[:len(p.fields)-1]
	case f.rtl:
		p.rtl.add(p.row) // Whatever it holds, it is read from the right
	}
}

// newline ends the row: blank cells to its end. It reports whether another row follows.
func (p *reader) newline() bool {
	p.endField()
	row := p.cells[p.row*p.w+p.x : (p.row+1)*p.w]
	for i := range row {
		row[i] = blank
	}
	p.row++
	p.x, p.cut, p.last, p.lastEnd = 0, false, -1, -1
	return p.row < p.h
}

// finish ends the last row of the frame and makes the rows after it blank.
func (p *reader) finish() {
	p.endField()
	rest := p.cells[p.row*p.w+p.x:]
	for i := range rest {
		rest[i] = blank
	}
}

// sgr applies the parameters of an SGR sequence, the bytes between "ESC [" and "m", to the
// style; false when they are not an SGR's (a private prefix, an intermediate byte), which
// leaves the style alone. A parameter it does not know is skipped and counted.
func (p *reader) sgr(s string) bool {
	if s == "" {
		p.style = Style{}
		return true
	}
	// The parameters: their values, and whether each is a sub-parameter (after ":").
	var (
		vals  [maxParams]int
		sub   [maxParams]bool
		n     int
		v     int
		colon bool
		over  bool
	)
	push := func() {
		if n < maxParams {
			vals[n], sub[n] = v, colon
			n++
		} else {
			over = true
		}
		v = 0
	}
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c >= '0' && c <= '9':
			if v = v*10 + int(c-'0'); v > maxParam {
				v = maxParam
			}
		case c == ';':
			push()
			colon = false
		case c == ':':
			push()
			colon = true
		case c < 0x20 || c == 0x7f: // A control character inside the sequence: not its
		default:
			return false
		}
	}
	push()
	if over {
		p.skipped++
	}
	st := p.style
	for i := 0; i < n; {
		code := vals[i]
		j := i + 1
		for j < n && sub[j] {
			j++
		}
		if subs := vals[i+1 : j]; len(subs) > 0 { // The colon form: 4:3, 38:2::r:g:b
			switch code {
			case 4:
				if subs[0] <= int(UnderlineDashed) {
					st.Attrs = st.Attrs.WithUnderline(UnderlineStyle(subs[0]))
				} else {
					p.skipped++
				}
			case 38, 48, 58:
				if c, ok := colonColor(subs); ok {
					st.setColor(code, c)
				} else {
					p.skipped++
				}
			default:
				p.skipped++
			}
			i = j
			continue
		}
		i++
		switch {
		case code == 0:
			st = Style{}
		case code == 1:
			st.Attrs |= Bold
		case code == 2:
			st.Attrs |= Faint
		case code == 3:
			st.Attrs |= Italic
		case code == 4:
			st.Attrs = st.Attrs.WithUnderline(UnderlineSingle)
		case code == 5, code == 6:
			st.Attrs |= Blink
		case code == 7:
			st.Attrs |= Reverse
		case code == 8:
			st.Attrs |= Conceal
		case code == 9:
			st.Attrs |= Strikethrough
		case code == 22:
			st.Attrs &^= Bold | Faint
		case code == 23:
			st.Attrs &^= Italic
		case code == 24:
			st.Attrs = st.Attrs.WithUnderline(UnderlineNone)
		case code == 25:
			st.Attrs &^= Blink
		case code == 27:
			st.Attrs &^= Reverse
		case code == 28:
			st.Attrs &^= Conceal
		case code == 29:
			st.Attrs &^= Strikethrough
		case code >= 30 && code <= 37:
			st.FG = Indexed(uint8(code - 30))
		case code == 39:
			st.FG = Default
		case code >= 40 && code <= 47:
			st.BG = Indexed(uint8(code - 40))
		case code == 49:
			st.BG = Default
		case code == 59:
			st.UL = Default
		case code >= 90 && code <= 97:
			st.FG = Indexed(uint8(code - 90 + 8))
		case code >= 100 && code <= 107:
			st.BG = Indexed(uint8(code - 100 + 8))
		case code == 38, code == 48, code == 58: // The semicolon form: 38;5;n, 38;2;r;g;b
			c, used, ok := semicolonColor(vals[i:n])
			if ok {
				st.setColor(code, c)
			} else {
				p.skipped++
			}
			i += used
		default:
			p.skipped++
		}
	}
	p.style = st
	return true
}

// setColor sets the colour the extended code names: 38 the foreground, 48 the background,
// 58 the underline.
func (s *Style) setColor(code int, c Color) {
	switch code {
	case 38:
		s.FG = c
	case 48:
		s.BG = c
	case 58:
		s.UL = c
	}
}

// semicolonColor reads the parameters after 38, 48 or 58 in the semicolon form, "5;n" or
// "2;r;g;b", and says how many it took. Anything else takes the rest: there is no telling
// where the next attribute starts.
func semicolonColor(vals []int) (c Color, used int, ok bool) {
	switch {
	case len(vals) >= 2 && vals[0] == 5:
		if vals[1] > 255 {
			return Default, 2, false
		}
		return Indexed(uint8(vals[1])), 2, true
	case len(vals) >= 4 && vals[0] == 2:
		return RGB(channel(vals[1]), channel(vals[2]), channel(vals[3])), 4, true
	}
	return Default, len(vals), false
}

// colonColor reads the sub-parameters of 38, 48 or 58: "5:n", "2:r:g:b", or "2:id:r:g:b"
// with a colour space id, often empty.
func colonColor(subs []int) (Color, bool) {
	switch {
	case len(subs) >= 2 && subs[0] == 5 && subs[1] <= 255:
		return Indexed(uint8(subs[1])), true
	case len(subs) == 4 && subs[0] == 2:
		return RGB(channel(subs[1]), channel(subs[2]), channel(subs[3])), true
	case len(subs) >= 5 && subs[0] == 2:
		return RGB(channel(subs[2]), channel(subs[3]), channel(subs[4])), true
	}
	return Default, false
}

// channel is v as a colour channel: a value over 255 is 255.
func channel(v int) uint8 { return uint8(min(v, 255)) }
