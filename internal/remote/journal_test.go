package remote

import (
	"encoding/json"
	"errors"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/2SSK/tops/internal/term"
	"github.com/2SSK/tops/internal/wire"
)

// followingHelper plays the helper following a journal: it reads the request, writes
// entries as journal events, waits until stdin ends, and answers with how many it wrote.
func followingHelper(got *wire.Request, entries ...string) execFunc {
	return func(_ string, stdin io.Reader, stdout, _ io.Writer) uint32 {
		dec := json.NewDecoder(stdin)
		_ = dec.Decode(got)
		for _, e := range entries {
			_ = json.NewEncoder(stdout).Encode(wire.Event{Kind: wire.EventJournal, Data: json.RawMessage(e)})
		}
		_, _ = io.Copy(io.Discard, dec.Buffered())
		_, _ = io.Copy(io.Discard, stdin) // until the workstation closes it
		_, _ = io.WriteString(stdout, `{"ok":true,"result":{"count":2}}`+"\n")
		return 0
	}
}

// TestNodeJournal: following, each entry comes as the helper writes it; closing stop ends the
// helper's stdin, and the op then answers.
func TestNodeJournal(t *testing.T) {
	var got wire.Request
	_, cfg := newNode(t, followingHelper(&got, `{"ts":"2026-12-25T14:35:47Z","unit":"temporal@history.service","level":"info","msg":"a","fields":{},"raw":"a"}`, `{"ts":"2026-12-25T14:35:48Z","unit":"temporal@history.service","level":"warn","msg":"b","fields":{},"raw":"b"}`))
	n := &Node{Client: mustDial(t, cfg), SHA256: sha, req: wire.Request{RunID: "r-1", By: "ssk@thinkpad"}}
	stop := make(chan struct{})
	var msgs []string
	res, err := n.Journal(t.Context(), wire.JournalArgs{Units: []string{"temporal@history.service"}, Follow: true}, stop, func(e wire.JournalEntry) error {
		if msgs = append(msgs, e.Msg); len(msgs) == 2 {
			close(stop) // Ctrl-C, once both came
		}
		return nil
	})
	if err != nil || res.Count != 2 || !slices.Equal(msgs, []string{"a", "b"}) {
		t.Errorf("%+v, %v, %q", res, err, msgs)
	}
	if string(got.Args) != `{"units":["temporal@history.service"],"lines":0,"sinceSeconds":0,"grep":"","follow":true}` {
		t.Errorf("args %s", got.Args)
	}
}

// TestNodeJournalFails: an entry each refuses ends the op with that error; one that does not
// decode is an error; a helper error is the op's.
func TestNodeJournalFails(t *testing.T) {
	var got wire.Request
	refused := errors.New("stdout closed")
	_, cfg := newNode(t, followingHelper(&got, `{"msg":"a"}`))
	n := &Node{Client: mustDial(t, cfg), SHA256: sha, req: wire.Request{RunID: "r-1", By: "ssk@thinkpad"}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := n.Journal(t.Context(), wire.JournalArgs{Follow: true}, nil, func(wire.JournalEntry) error { return refused }); !errors.Is(err, refused) {
			t.Errorf("each fails: %v", err)
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the op did not end when each failed")
	}
	_, cfg = newNode(t, followingHelper(&got, `{"ts":1}`))
	n = &Node{Client: mustDial(t, cfg), SHA256: sha, req: wire.Request{RunID: "r-1"}}
	if _, err := n.Journal(t.Context(), wire.JournalArgs{}, nil, func(wire.JournalEntry) error { return nil }); err == nil {
		t.Error("an entry that does not decode: no error")
	}
	_, cfg = newNode(t, helperReplies(&got, `{"ok":false,"error":{"code":"helper.bad_request","message":"args: no unit"}}`, 2))
	n = &Node{Client: mustDial(t, cfg), SHA256: sha, req: wire.Request{RunID: "r-1"}}
	var ue *term.UserError
	if _, err := n.Journal(t.Context(), wire.JournalArgs{}, nil, func(wire.JournalEntry) error { return nil }); !errors.As(err, &ue) || ue.Code != "helper.bad_request" {
		t.Errorf("helper error: %v", err)
	}
}
