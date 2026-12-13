package render

import (
	"io/fs"
	"strings"

	"github.com/2SSK/tops/internal/settings"
	"go.yaml.in/yaml/v3"
)

const mib = 1 << 20

// Effect is what installing a changed file does to the node's roles (backend schema "Files on
// a node"). apply groups a node's changed files by it: one restart per role, however many of
// its files changed.
type Effect string

// The effects of the files rendered so far.
const (
	RestartRole Effect = "restart role"        // the file's role restarts
	RestartAll  Effect = "restart all roles"   // every role on the node restarts
	Dynamic     Effect = "hot or restart role" // plan decides from the classes of the changed keys
	HotReload   Effect = "hot-reload"          // plan's Dynamic when every changed key is hot :nothing restarts
)

// SharedEnvPath is the environment every role on a node starts with: the secrets.
const SharedEnvPath = "/etc/temporal/temporal.env"

// ConfigPath is a role's server config.
func ConfigPath(role string) string { return "/etc/temporal/" + role + ".yaml" }

// EnvPath is a role's own environment, read after SharedEnvPath.
func EnvPath(role string) string { return "/etc/temporal/" + role + ".env" }

// DynamicConfigPath is a role's dynamic config.
func DynamicConfigPath(role string) string { return "/etc/temporal/dynamicconfig-" + role + ".yaml" }

// UnitPath is the unit each role runs as an instance of: temporal@<role>.service.
const UnitPath = "/etc/systemd/system/temporal@.service"

// LimitsPath is a role's drop-in for its unit: its memory and CPU limits.
func LimitsPath(role string) string {
	return "/etc/systemd/system/temporal@" + role + ".service.d/limits.conf"
}

// File is one rendered file and how tops installs it
type File struct {
	Path    string
	Content []byte
	Mode    fs.FileMode
	Owner   string
	Group   string
	Role    string // "" for a file every role on the node shares
	Effect  Effect
	Secret  bool // KEY=VALUE lines of secrets: plan shows the keys, never a value
}

// FileSet is every file tops installs on a node: the shared files first, then each role's in
// stage order.
type FileSet []File

// roleData is what a role's env and limits files see: its sizes, limits in MiB.
type roleData struct {
	NodeInput
	Role                              string
	MemoryHigh, MemoryMax, GoMemLimit int64 // MiB
	CPUWeight                         int
	Settings                          string
}

// Render renders every file of a node.
func Render(in NodeInput) (FileSet, error) {
	todo := []fromTemplate{
		{File{Path: UnitPath, Mode: 0o644, Owner: "root", Group: "root", Effect: RestartAll}, "temporal@.service", nil},
		{File{Path: SharedEnvPath, Mode: 0o600, Owner: "root", Group: "root", Effect: RestartAll, Secret: true}, "temporal.env", in},
	}
	for _, r := range in.Roles {
		todo = append(todo, roleFiles(in, r)...)
	}
	files := make(FileSet, len(todo))
	for i, t := range todo {
		content, err := execute(t.template, t.data)
		if err != nil {
			return nil, err
		}
		files[i] = t.File
		files[i].Content = content
	}
	return files, nil
}

// fromTemplate is a file still to render: everything but its content, and what renders it.
type fromTemplate struct {
	File
	template string
	data     any
}

// roleFiles lists one role's files: its server config, environment and systemd limits.
func roleFiles(in NodeInput, r RoleInput) []fromTemplate {
	d := roleData{
		NodeInput:  in,
		Role:       r.Role,
		MemoryHigh: r.Size.MemoryHigh / mib,
		MemoryMax:  r.Size.MemoryMax / mib,
		GoMemLimit: r.Size.GoMemLimit / mib,
		CPUWeight:  r.Size.CPUWeight,
		Settings:   dynamicConfig(r.Dynamic),
	}
	return []fromTemplate{
		{File{Path: ConfigPath(r.Role), Mode: 0o640, Owner: "root", Group: "temporal", Role: r.Role, Effect: RestartRole}, "server.yaml", newServerData(in, r)},
		{File{Path: EnvPath(r.Role), Mode: 0o640, Owner: "root", Group: "temporal", Role: r.Role, Effect: RestartRole}, "role.env", d},
		{File{Path: LimitsPath(r.Role), Mode: 0o644, Owner: "root", Group: "root", Role: r.Role, Effect: RestartRole}, "limits.conf", d},
		{File{Path: DynamicConfigPath(r.Role), Mode: 0o640, Owner: "root", Group: "temporal", Role: r.Role, Effect: Dynamic}, "dynamicconfig.yaml", d},
	}
}

// dynamicConfig is a role's merged dynamic config in Temporal's file format: the keys sorted,
// each key's values in the order the fleet wrote them.
func dynamicConfig(f settings.File) string {
	m := make(map[string][]settings.Value, len(f))
	for key, e := range f {
		m[key] = e.Values
	}
	var b strings.Builder
	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)
	// settings.Parse decoded every value from YAML, so every value encodes.
	_ = enc.Encode(m)
	_ = enc.Close()
	return b.String()
}
