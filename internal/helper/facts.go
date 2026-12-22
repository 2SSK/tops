package helper

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/2SSK/tops/internal/wire"
)

// Where Temporal's releases live on a node (backend schema "Files tops installs"), and
// where tops keeps its own state (backend schema "Node state").
const (
	releasesDir = "/opt/temporal/releases"
	currentLink = "/opt/temporal/current"
	appliedFile = "/var/lib/tops/applied.json"
)

// Facts reads the files tops would write, and those it last wrote, the tops-wned directories,
// the installed releases, and Temporal's systemd units.
func (h Host) Facts(ctx context.Context, args wire.FactsArgs) (wire.Facts, error) {
	names, err := h.names()
	if err != nil {
		return wire.Facts{}, err
	}
	f := wire.Facts{Files: map[string]wire.FileState{}, Unknown: []string{}, Releases: []string{}}
	if f.Applied, err = h.applied(); err != nil {
		return wire.Facts{}, err
	}
	for path, want := range wanted(args.Want, f.Applied) {
		if f.Files[path], err = h.fileState(path, want, names); err != nil {
			return wire.Facts{}, err
		}
	}
	for _, dir := range args.Dirs {
		if f.Unknown, err = h.unknown(dir, args.Want, f.Unknown); err != nil {
			return wire.Facts{}, err
		}
	}
	slices.Sort(f.Unknown)
	if f.Current, err = h.current(); err != nil {
		return wire.Facts{}, err
	}
	if f.Releases, err = h.releases(); err != nil {
		return wire.Facts{}, err
	}
	if f.Units, err = h.units(ctx); err != nil {
		return wire.Facts{}, err
	}
	return f, nil
}

// wanted is want, and each other path applied holds as tops last wrote it: drift, which
// renders nothing, reads those against applied.json.
func wanted(want map[string]string, applied *wire.Applied) map[string]string {
	all := maps.Clone(want)
	if all == nil {
		all = map[string]string{}
	}
	if applied != nil {
		for path, a := range applied.Files {
			if _, ok := all[path]; !ok {
				all[path] = a.SHA256
			}
		}
	}
	return all
}

// fileState reads one file. Its content travels only when it differs from what tops
// would write, so the workstation can show the differ.
func (h Host) fileState(path, want string, n names) (wire.FileState, error) {
	full := filepath.Join(h.Root, path)
	info, err := os.Stat(full)
	if errors.Is(err, fs.ErrNotExist) {
		return wire.FileState{Exists: false}, nil
	}
	if err != nil {
		return wire.FileState{}, fmt.Errorf("stat %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return wire.FileState{}, fmt.Errorf("%s is not a regular file", path)
	}
	content, err := os.ReadFile(filepath.Clean(full))
	if err != nil {
		return wire.FileState{}, fmt.Errorf("read %s: %w", path, err)
	}
	sum := sha256.Sum256(content)
	st := wire.FileState{
		Exists: true,
		SHA256: hex.EncodeToString(sum[:]),
		Mode:   fmt.Sprintf("%04o", info.Mode().Perm()),
	}
	if sys, ok := info.Sys().(*syscall.Stat_t); ok {
		st.Owner = n.user(sys.Uid)
		st.Group = n.group(sys.Gid)
	}
	if st.SHA256 != want {
		st.Content = content
	}
	return st, nil
}

// unknown appends the files under dir that are not in want. A missing dir has none.
func (h Host) unknown(dir string, want map[string]string, found []string) ([]string, error) {
	err := filepath.WalkDir(filepath.Join(h.Root, dir), func(full string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return fs.SkipDir
		}
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		path := "/" + strings.TrimPrefix(filepath.ToSlash(strings.TrimPrefix(full, h.Root)), "/")
		if _, ok := want[path]; !ok && !slices.Contains(found, path) {
			found = append(found, path)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", dir, err)
	}
	return found, nil
}

// current returns the release current points to, "" when there is none yet.
func (h Host) current() (string, error) {
	target, err := os.Readlink(filepath.Join(h.Root, currentLink))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read %s: %w", currentLink, err)
	}
	return target, nil
}

// releases returns the installed release directories, sorted.
func (h Host) releases() ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(h.Root, releasesDir))
	if errors.Is(err, fs.ErrNotExist) {
		return []string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", releasesDir, err)
	}
	found := []string{}
	for _, e := range entries {
		if e.IsDir() {
			found = append(found, e.Name())
		}
	}
	return found, nil
}

// applied reads what the last apply wrote here, nil on a node tops never managed. The
// helper wrote the file itself, so anything it cannot decode strictly is corrupt.
func (h Host) applied() (*wire.Applied, error) {
	f, err := os.Open(filepath.Join(h.Root, appliedFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", appliedFile, err)
	}
	defer func() { _ = f.Close() }()
	var a wire.Applied
	if err := decodeStrict(f, &a); err != nil {
		return nil, fmt.Errorf("%s is corrupt: %w", appliedFile, err)
	}
	return &a, nil
}

// names maps user and group ids to names and back, from /etc/passwd and /etc/group.
type names struct {
	users, groups map[uint32]string
	uids, gids    map[string]uint32 // two names may share an id: each keeps its own
}

func (n names) user(id uint32) string  { return nameOr(n.users, id) }
func (n names) group(id uint32) string { return nameOr(n.groups, id) }

// nameOr returns the name of id, or the id itself when it has none.
func nameOr(m map[uint32]string, id uint32) string {
	if name, ok := m[id]; ok {
		return name
	}
	return strconv.FormatUint(uint64(id), 10)
}

func (h Host) names() (names, error) {
	users, uids, err := readIDs(filepath.Join(h.Etc, "passwd"))
	if err != nil {
		return names{}, err
	}
	groups, gids, err := readIDs(filepath.Join(h.Etc, "group"))
	if err != nil {
		return names{}, err
	}
	return names{users: users, groups: groups, uids: uids, gids: gids}, nil
}

// readIDs reads "name:x:id:..." lines, the format of both /etc/passwd and /etc/group: each
// id's name, and each name's id.
func readIDs(file string) (map[uint32]string, map[string]uint32, error) {
	b, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", filepath.Base(file), err)
	}
	byID, byName := map[uint32]string{}, map[string]uint32{}
	for line := range bytes.Lines(b) {
		f := strings.Split(strings.TrimSpace(string(line)), ":")
		if len(f) < 3 {
			continue
		}
		if id, err := strconv.ParseUint(f[2], 10, 32); err == nil {
			byID[uint32(id)], byName[f[0]] = f[0], uint32(id)
		}
	}
	return byID, byName, nil
}
