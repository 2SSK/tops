package rollout

import (
	"slices"

	"github.com/2SSK/tops/internal/plan"
	"github.com/2SSK/tops/internal/render"
	"github.com/2SSK/tops/internal/spec"
	"github.com/2SSK/tops/internal/wire"
)

// reversed is the action that undoes a  change's.
var reversed = map[string]string{
	wire.ChangeCreate: wire.ChangeRemove,
	wire.ChangeUpdate: wire.ChangeUpdate,
	wire.ChangeRemove: wire.ChangeCreate,
}

// Undo is the target that rolls back the run rec records on n, the i-th node of the spec:
// every path the run changed there, brought back as the run brought it. A file whose role
// the run restarted comes back as that role restarts, between its gates; a shared done that
// restarted every role, with the first; the rest at once, before any restart, a dynamic
// config reloading its role.
func Undo(n spec.Node, i int, rec wire.History) Target {
	p := plan.NodePlan{Name: n.Name, Reachable: true, Roles: []plan.RoleChange{}, Files: []plan.FileChange{}}
	reloads := map[string]bool{}
	for _, c := range rec.Changes {
		effect := render.HotReload
		switch {
		case slices.Contains(rec.Restarted, c.Role):
			effect = render.RestartRole
		case c.Role == "" && c.Effect == string(render.RestartAll) && len(rec.Restarted) > 0:
			effect = render.RestartAll
		case c.Effect == string(render.Dynamic):
			reloads[c.Role] = true
		}
		p.Files = append(p.Files, plan.FileChange{Path: c.Path, Role: c.Role, Action: plan.Action(reversed[c.Action]), Effect: effect})
	}
	for _, role := range spec.Roles {
		restart := slices.Contains(rec.Restarted, role)
		if restart || reloads[role] {
			p.Roles = append(p.Roles, plan.RoleChange{Role: role, Action: plan.Keep, Restart: restart, HotReload: !restart})
		}
	}
	return Target{Node: Node{Node: n}, Index: i, Plan: p, Undo: rec.Changes}
}

// undone is each of changes a rollback brought back, as the rollback changed it: the action
// reversed, the hashed swapped.
func undone(changes []wire.Change, written, removed []string) []wire.Change {
	out := []wire.Change{}
	for _, c := range changes {
		if slices.Contains(written, c.Path) || slices.Contains(removed, c.Path) {
			out = append(out, wire.Change{
				Path:         c.Path,
				Role:         c.Role,
				Action:       reversed[c.Action],
				Effect:       c.Effect,
				BeforeSHA256: c.AfterSHA256,
				AfterSHA256:  c.BeforeSHA256,
			})
		}
	}
	return out
}
