package term

import "io"

// clearLine moves to the start of the line and erases it.
const clearLine = "\r\x1b[K"

// Live is the live line (design brief "Streams, TTY and colour"): one line on a terminal,
// rewritten in place, cleared before anything else is written there. A nil *Live shows
// nothing: there is no terminal for it. Live is not safe for concurrent use.
type Live struct {
	w     io.Writer
	width func() int // the terminal's columns now: it can be resized while the line shows
	shown bool
}

// NewLive returns the live line on the terminal w, width columns wide.
func NewLive(w io.Writer, width func() int) *Live {
	return &Live{w: w, width: width}
}

// Show writes text as the line, in place of what it showed. "" clears it.
func (l *Live) Show(text string) {
	if l == nil {
		return
	}
	text = cut(text, l.width())
	if text == "" {
		l.Clear()
		return
	}
	_, _ = io.WriteString(l.w, clearLine+text) // a view: a line that  cannot be written is dropped
	l.shown = true
}

// Clear erases the line, if it shows one, so that other output starts on an empty line.
func (l *Live) Clear() {
	if l == nil || !l.shown {
		return
	}
	_, _ = io.WriteString(l.w, clearLine)
	l.shown = false
}

// cut is text in at most width-1 columns, ending in ... when it was longer: text that reaches
// the last column wraps on some terminals, and \r then rewrites only its second line.
func cut(text string, width int) string {
	r := []rune(text)
	switch {
	case len(r) < width:
		return text
	case width < 2:
		return ""
	}
	return string(r[:width-2]) + "\u2026"
}
