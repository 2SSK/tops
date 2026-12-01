package fleet

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/2SSK/tops/internal/spec"
	"github.com/2SSK/tops/internal/term"
)

// SpecSHA256 is the hash of the spec as tops loads it, which every history record keeps:
// cluster.yaml, base/common.yaml, each role's base file, then overrides.yaml. Each file is
// hashed after its name and length, so no two different specs hash alike. A file that does
// not exist is left out, as Settings leaves it out.
func (e *Env) SpecSHA256() (string, error) {
	files := []string{e.File, filepath.Join("base", "common.yaml")}
	for _, role := range spec.Roles {
		files = append(files, filepath.Join("base", role+".yaml"))
	}
	files = append(files, filepath.Join("environments", e.Name, "overrides.yaml"))
	h := sha256.New()
	for _, file := range files {
		data, err := os.ReadFile(filepath.Clean(filepath.Join(e.Root, file)))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", &term.UserError{
				Code: "spec.unreadable",
				What: "cannot read " + file,
				Why:  err.Error(),
				Fix:  "check the file",
			}
		}
		h.Write(fmt.Appendf(nil, "%s %d\n", filepath.ToSlash(file), len(data)))
		h.Write(data)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
