package helper

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/2SSK/tops/internal/wire"
)

const codeSnapshotMissing = "snapshot.missing"

// Restore brings back r's paths as they were before r's snapshot's apply: content, mode,
// owner and group, link or absence. It saves what is there now under applyID, so a restore
// can be restored. Every path is found and its saved content read and checked before the
// first change. It drops no snapshot: a retry must still find the one it restores.
func (h Host) Restore(applyID string, r wire.Restore) (wire.WriteResult, error) {
	m, ok, err := h.manifest(r.Snapshot)
	if err != nil {
		return wire.WriteResult{}, err
	}
	if !ok {
		return wire.WriteResult{}, snapshotMissing(r.Snapshot, errors.New("this node has no such snapshot"))
	}
	var w wire.Write
	var links []link
	for _, path := range r.Paths {
		i := slices.IndexFunc(m.Entries, func(e snapshotEntry) bool {
			return e.Path == path
		})
		if i < 0 {
			return wire.WriteResult{}, snapshotMissing(r.Snapshot, errors.New(path+": not in it"))
		}
		switch e := m.Entries[i]; e.Kind {
		case "absent":
			w.Remove = append(w.Remove, e.Path)
		case "symlink":
			links = append(links, link{e.Path, e.Target})
		default:
			b, err := h.saved(r.Snapshot, e.SHA256)
			if err != nil {
				return wire.WriteResult{}, snapshotMissing(r.Snapshot, fmt.Errorf("%s: %w", e.Path, err))
			}
			w.Files = append(w.Files, wire.File{Path: e.Path, Content: b, Mode: e.Mode, Owner: e.Owner, Group: e.Group})
		}
	}
	return h.put(applyID, w, links)
}

// saved is the content a snapshot holds by its sha256.
func (h Host) saved(snapshot, sum string) ([]byte, error) {
	b, err := os.ReadFile(filepath.Join(h.Root, snapshotsDir, snapshot, "files", sum)) //nolint:gosec // our own state, the id checked
	if err != nil {
		return nil, err
	}
	if got := sha256.Sum256(b); hex.EncodeToString(got[:]) != sum {
		return nil, errors.New("the saved content is damaged")
	}
	return b, nil
}

func snapshotMissing(snapshot string, err error) error {
	return &wire.Error{Code: codeSnapshotMissing, Message: "restore " + snapshot, Detail: err.Error()}
}

// checkRestore refuses ids that are not apply ids, a restore of the run's own snapshot,
// which it is about to add to, and one of no path.
func checkRestore(applyID string, r wire.Restore) error {
	for _, id := range []string{applyID, r.Snapshot} {
		if !applyIDName.MatchString(id) {
			return fmt.Errorf("apply id %s is not one", id)
		}
	}
	switch {
	case applyID == r.Snapshot:
		return fmt.Errorf("%s would restore its own snapshot", applyID)
	case len(r.Paths) == 0:
		return errors.New("no path to restore")
	}
	return nil
}
