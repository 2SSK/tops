package remote

import (
	"slices"
	"testing"

	"github.com/2SSK/tops/internal/wire"
)

// TestNodeTop: top runs the helper of this build with the units and the sample, and no
// apply id: it only reads.
func TestNodeTop(t *testing.T) {
	var got wire.Request
	s, cfg := newNode(t, helperReplies(&got, `{"ok":true,"result":{"units":{"temporal@history.service":{"active":"active","cpuWeight":209,"memHighBytes":514850816}}}}`, 0))
	n := &Node{Client: mustDial(t, cfg), SHA256: sha, req: wire.Request{RunID: "r-1", By: "ssk@thinkpad"}}
	r, err := n.Top(t.Context(), wire.TopArgs{Units: []string{"temporal@history.service"}, SampleMs: 1000})
	if err != nil || r.Units["temporal@history.service"].CPUWeight != 209 || r.Units["temporal@history.service"].MemHigh != 514850816 {
		t.Errorf("top = %+v, %v", r, err)
	}
	if got.ApplyID != "" || string(got.Args) != `{"units":["temporal@history.service"],"sampleMs":1000}` {
		t.Errorf("request = %+v, args %s", got, got.Args)
	}
	if cmds := s.commands(); !slices.Equal(cmds, []string{cmdHelper(sha, wire.OpTop)}) {
		t.Errorf("commands = %q", cmds)
	}
}
