package twin

import (
	"strings"

	"charm.land/bubbles/v2/textinput"
)

// Right-to-left text in Twin's text fields, in a Session's window: bidi.go has the marks
// and their rules, this file what a field's value is.
//
//   - Every field is a textinput, drawn by its View: the prompt, then the part of the value
//     in view (it scrolls when the field has a width and the value is wider), with the
//     cursor as a cell of it, in another style, or a blank in that style after its last
//     character. Twin never hands the host a cursor of its own, so the cursor needs
//     nothing more than to be in the field: it is drawn where its cell goes. A value of
//     Hebrew has it on the character it stands on, and after the last one at the value's
//     left end.
//   - The value in view, with the cursor's cell, is one field (bidiMarks.input). Its base
//     is that of the whole value's first letter, not of the part in view, so that a long
//     value does not turn round as it scrolls; a value with no right-to-left character is
//     not marked, and an empty one shows its placeholder as it is. The prompt, a label and
//     the blanks that fill the field are Twin's own and stay outside.
//   - Where a value read from the right sits is said in one place, fieldPlace.flushRight:
//     after its prompt on a line (the status line's prompts, a pane's filter), where the
//     field is the value's cells; flush right in a dialog's box, where the field is the
//     whole width the input has, blanks included, as a GTK or Qt entry shows it.
//   - Shell text reads from the left whatever it starts with: the command line and each
//     line of the command history are one left-to-right field (fieldShell, bidiMarks.shell),
//     as a line of source code is in the viewer.
//   - The keys are not changed, nor anything in Update: Left and Right move through the
//     value in the order it is stored, so in right-to-left text Left moves the cursor to
//     the right on the screen.
//   - No mark is ever in a value: marks are made when the field is drawn, around what
//     View wrote. The model, a paste, the history file and what an operation is given hold
//     the value alone. A value cannot hold a mark's ESC either: textinput's sanitizing
//     drops control characters from what is typed, pasted or set.

// fieldPlace is where a text field is drawn, which says how its value is laid out.
type fieldPlace uint8

const (
	fieldLine  fieldPlace = iota // After a prompt on a line: the status line's prompts, a pane's filter
	fieldBox                     // In a dialog's box, with a width of its own
	fieldShell                   // Shell text, on a line: read from the left whatever it holds
)

// flushRight reports whether a value read from the right is flush right in a field at p:
// the field is then the whole width the input has. The one place that chooses it.
func (p fieldPlace) flushRight() bool { return p == fieldBox }

// input is in.View() for a window: the value in view, with the cursor's cell, is a text
// read from the side of the whole value's first letter (from the left at fieldShell), and
// the prompt and the blanks that fill the field are outside it unless the value is flush
// right there (fieldPlace.flushRight). It is the View itself with the marks off, for a
// value with no right-to-left character and for the placeholder of an empty one.
func (b bidiMarks) input(in textinput.Model, place fieldPlace) string {
	view := in.View()
	if !b {
		return view
	}
	rtl, first := direction(in.Value())
	if !rtl {
		return view
	}
	prompt := inputStyle(in).Prompt.Render(in.Prompt) // As View writes it, before the value
	if !strings.HasPrefix(view, prompt) {
		return view
	}
	body := view[len(prompt):]
	if first && place != fieldShell {
		if place.flushRight() {
			return prompt + marked(sdsRTL, body)
		}
		text, fill := inputFill(in, body)
		return prompt + marked(sdsRTL, text) + fill
	}
	text, fill := inputFill(in, body)
	return prompt + marked(sdsLTR, text) + fill
}

// inputFill splits body, what a textinput's View wrote after the prompt, into the value
// in view with the cursor's cell and the blanks View filled the field's width with after
// it. View writes those as one more piece of text in the text's style; a field with no
// width has none.
func inputFill(in textinput.Model, body string) (text, fill string) {
	// Not by the view's width: textinput fills by a count of its own, which takes a blank
	// with a spacing mark on it for two cells where ansi.StringWidth counts one. A value
	// scrolled through the field has no such piece after it, which the rest finds.
	if in.Width() <= 0 {
		return body, "" // Not filled: no width
	}
	const probe = "x"
	styled := inputStyle(in).Text.Inline(true).Render(probe)
	at := strings.Index(styled, probe)
	if at < 0 {
		return body, ""
	}
	before, after := styled[:at], styled[at+len(probe):]
	if !strings.HasSuffix(body, after) {
		return body, ""
	}
	// The cursor's blank after the last character is no such blank: it is in the cursor's
	// style, whatever the text's (a field without the keyboard has no cursor to keep).
	rest := strings.TrimRight(body[:len(body)-len(after)], " ")
	blanks := len(body) - len(after) - len(rest)
	if blanks <= 0 || !strings.HasSuffix(rest, before) {
		return body, "" // The blanks are the value's own, typed at its end
	}
	cut := len(rest) - len(before)
	return body[:cut], body[cut:]
}

// inputStyle is the style in draws its prompt and its text in: with the keyboard or without.
func inputStyle(in textinput.Model) textinput.StyleState {
	if in.Focused() {
		return in.Styles().Focused
	}
	return in.Styles().Blurred
}

// shell marks s, a line of shell text as it is cut to its cells, as one text read from
// the left: a line of the command history. It is s itself with the marks off or with no
// right-to-left character.
func (b bidiMarks) shell(s string) string {
	if !b {
		return s
	}
	if rtl, _ := direction(s); !rtl {
		return s
	}
	return marked(sdsLTR, s)
}
