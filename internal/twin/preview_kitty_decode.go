package twin

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"

	"github.com/charmbracelet/x/ansi/kitty"
)

// The Kitty graphics protocol read back, for a host that is not a terminal (the GUI's
// window): SessionOptions.Graphics hands it the bytes Twin writes, and DecodeGraphics
// turns them into what they say. The rules:
//
//   - It reads only what kittyTransmit and kittyDelete write, not the protocol: every
//     command it finds is written again by the one of the two that made it, and anything
//     that does not come out as the very bytes read is refused. So it has no notion of the
//     format of its own to drift: a change of what Twin writes is refused here until the
//     decoder knows it, which TestDecodeGraphics and FuzzDecodeGraphics say at once.
//   - A session reports no tmux, so nothing is wrapped for its passthrough, and bytes that
//     are refuse like any others.
//   - It never panics and its work is linear in the bytes. All of a write is read or none:
//     an error comes with no commands.

// GraphicsCommand is one thing Twin tells the terminal about a picture: to show it, or
// with Delete to forget it.
type GraphicsCommand struct {
	// ID names the image, never 0: its placeholder cells carry it as their foreground
	// colour (cellgrid.Cell.Placement).
	ID uint32
	// Delete: the image and its pixels are to be forgotten; the other fields are zero.
	Delete bool
	// Cols and Rows are the grid of placeholder cells the picture is fitted into, its
	// shape kept and centred, as a terminal fits a virtual placement: 1 to 297 each, the
	// rows and columns the protocol can name (kittyMaxCells).
	Cols, Rows int
	// PNG is the picture: Twin's own encoding of the pixels it decoded, never the file's
	// bytes; at most SessionOptions.PicturePixels of them, with no side over PictureSide
	// (2^21 pixels and any side when the host asked for neither).
	PNG []byte
}

// errGraphics is what DecodeGraphics refuses with.
var errGraphics = errors.New("twin: not the Kitty graphics commands Twin writes")

// DecodeGraphics reads what Twin wrote to SessionOptions.Graphics in one call: the
// commands, in order. Anything else is an error, with no commands: see the rules above.
func DecodeGraphics(b []byte) ([]GraphicsCommand, error) {
	var cmds []GraphicsCommand
	for at := 0; at < len(b); {
		cmd, n, err := decodeGraphicsCommand(b[at:])
		if err != nil {
			return nil, fmt.Errorf("%w: command %d, at byte %d: %w", errGraphics, len(cmds)+1, at, err)
		}
		cmds = append(cmds, cmd)
		at += n
	}
	return cmds, nil
}

// decodeGraphicsCommand reads the command b starts with, and says how many bytes it is.
func decodeGraphicsCommand(b []byte) (cmd GraphicsCommand, n int, err error) {
	keys, data, n, err := graphicsSequence(b)
	if err != nil {
		return cmd, 0, err
	}
	if keys.id == 0 {
		return cmd, 0, errors.New("no image id")
	}
	var written []byte
	switch keys.action {
	case kitty.Delete:
		cmd = GraphicsCommand{ID: keys.id, Delete: true}
		written = []byte(kittyDelete(cmd.ID, false))
	case kitty.TransmitAndPut:
		if keys.cols < 1 || keys.cols > kittyMaxCells || keys.rows < 1 || keys.rows > kittyMaxCells {
			return cmd, 0, fmt.Errorf("a grid of %d×%d cells", keys.cols, keys.rows)
		}
		// The chunks first, which are parts of b, so that the picture is made in one piece.
		chunks, total := [][]byte{data}, len(data)
		for more := keys.more; more; {
			next, chunk, size, err := graphicsSequence(b[n:])
			if err != nil {
				return cmd, 0, fmt.Errorf("a picture cut short: %w", err)
			}
			if next.action != 0 || next.id != 0 {
				return cmd, 0, errors.New("a picture cut short by another command")
			}
			chunks, total = append(chunks, chunk), total+len(chunk)
			n, more = n+size, next.more
		}
		png := make([]byte, 0, base64.StdEncoding.DecodedLen(total))
		for _, chunk := range chunks {
			var err error
			if png, err = base64.StdEncoding.AppendDecode(png, chunk); err != nil {
				return cmd, 0, err
			}
		}
		cmd = GraphicsCommand{ID: keys.id, Cols: keys.cols, Rows: keys.rows, PNG: png}
		written = kittyTransmit(cmd.ID, cmd.Cols, cmd.Rows, cmd.PNG, false)
	default:
		return cmd, 0, errors.New("neither a picture nor a deletion")
	}
	if !bytes.Equal(written, b[:n]) {
		return GraphicsCommand{}, 0, errors.New("not as Twin writes it")
	}
	return cmd, n, nil
}

// graphicsKeys are the keys of one sequence that say which command it is; the comparison
// with what Twin writes looks at the others.
type graphicsKeys struct {
	action     byte // a
	id         uint32
	cols, rows int
	more       bool // m=1: the picture's data goes on in the next sequence
}

var (
	graphicsStart = []byte("\x1b_G")
	graphicsEnd   = []byte("\x1b\\")
)

// graphicsSequence reads the sequence b starts with, APC G keys [; data] ST: its keys, its
// data and its length in bytes.
func graphicsSequence(b []byte) (keys graphicsKeys, data []byte, n int, err error) {
	if !bytes.HasPrefix(b, graphicsStart) {
		return keys, nil, 0, errors.New("no graphics sequence")
	}
	body := b[len(graphicsStart):]
	end := bytes.Index(body, graphicsEnd)
	if end < 0 {
		return keys, nil, 0, errors.New("a sequence with no end")
	}
	control, data, _ := bytes.Cut(body[:end], []byte{';'})
	for pair := range bytes.SplitSeq(control, []byte{','}) {
		name, value, _ := bytes.Cut(pair, []byte{'='})
		if len(name) != 1 || len(value) == 0 {
			return keys, nil, 0, fmt.Errorf("the key %q", pair)
		}
		var num uint64
		if name[0] != 'a' && name[0] != 'd' { // The two whose value is a letter
			if num, err = strconv.ParseUint(string(value), 10, 32); err != nil {
				return keys, nil, 0, fmt.Errorf("the key %q", pair)
			}
		}
		switch name[0] {
		case 'a':
			keys.action = value[0]
		case 'i':
			keys.id = uint32(num)
		case 'c':
			keys.cols = int(min(num, kittyMaxCells+1))
		case 'r':
			keys.rows = int(min(num, kittyMaxCells+1))
		case 'm':
			keys.more = num == 1
		}
	}
	return keys, data, len(graphicsStart) + end + len(graphicsEnd), nil
}
