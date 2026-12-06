package term

import (
	"bytes"
	"testing"
)

// TestLive: each line replaces the one before it, cut to the terminal's width as it is now;
// a cleared line is erased once, and an empty one is a clear.
func TestLive(t *testing.T) {
	var b bytes.Buffer
	width := 10
	l := NewLive(&b, func() int { return width })
	l.Clear() // nothing shows yet: nothing to erase
	l.Show("0:01 stage")
	l.Show("0:02 stage")
	l.Clear()
	l.Clear()
	l.Show("") // nothing shows: nothing to erase
	l.Show("0:03 vps-01, vps-02")
	width = 1
	l.Show("0:04 stage") // too narrow for any of it: erased
	want := "\r\x1b[K0:01 sta…" + "\r\x1b[K0:02 sta…" + "\r\x1b[K" + "\r\x1b[K0:03 vps…" + "\r\x1b[K"
	if got := b.String(); got != want {
		t.Errorf("written %q\nwant    %q", got, want)
	}
}

// TestLiveNone: without a terminal there is no line: showing and clearing it do nothing.
func TestLiveNone(_ *testing.T) {
	var l *Live
	l.Show("0:01 stage")
	l.Clear()
}

func TestCut(t *testing.T) {
	for _, c := range []struct {
		text  string
		width int
		want  string
	}{
		{"0:01 stage", 11, "0:01 stage"},
		{"0:01 stage", 10, "0:01 sta…"},
		{"0:01 ✓ stage", 8, "0:01 ✓…"}, // runes, not bytes
		{"0:01", 2, "…"},
		{"0:01", 1, ""},
	} {
		if got := cut(c.text, c.width); got != c.want {
			t.Errorf("cut(%q, %d) = %q, want %q", c.text, c.width, got, c.want)
		}
	}
}
