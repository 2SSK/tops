package rollout

import (
	"reflect"
	"slices"
	"testing"

	"github.com/2SSK/tops/internal/plan"
	"github.com/2SSK/tops/internal/render"
	"github.com/2SSK/tops/internal/wire"
)

const undone1 = "20261219T100000Z-a1a1"

// failedApply is vps-01's record of an apply that failed after restarting history: it
// changed history's config and the unit, reloaded the frontend's dynamic config, removed a
// stray file, and created matching's config without restarting matching.
func failedApply() wire.History {
	return wire.History{
		ApplyID: undone1, Command: "apply", Node: "vps-01", Result: wire.ResultFailed,
		Changes: []wire.Change{
			{Path: historyConf, Role: "history", Action: wire.ChangeUpdate, Effect: string(render.RestartRole), BeforeSHA256: "h0", AfterSHA256: "h1"},
			{Path: frontendDC, Role: "frontend", Action: wire.ChangeUpdate, Effect: string(render.Dynamic), BeforeSHA256: "f0", AfterSHA256: "f1"},
			{Path: unit, Action: wire.ChangeUpdate, Effect: string(render.RestartAll), BeforeSHA256: "u0", AfterSHA256: "u1"},
			{Path: stray, Action: wire.ChangeRemove},
			{Path: matchingConf, Role: "matching", Action: wire.ChangeCreate, Effect: string(render.RestartRole), AfterSHA256: "m1"},
		},
		Restarted: []string{"history"},
		Started:   []string{},
		Stopped:   []string{},
	}
}

// TestUndo: each change comes back reversed; with the restart of its role when the run
// restarted it, the unit with the first restart, and the rest at once.
func TestUndo(t *testing.T) {
	got := Undo(labNodes()[0].Node, 0, failedApply())
	want := plan.NodePlan{
		Name: "vps-01", Reachable: true,
		Files: []plan.FileChange{
			{Path: historyConf, Role: "history", Action: plan.Update, Effect: render.RestartRole},
			{Path: frontendDC, Role: "frontend", Action: plan.Update, Effect: render.HotReload},
			{Path: unit, Action: plan.Update, Effect: render.RestartAll},
			{Path: stray, Action: plan.Create, Effect: render.HotReload},
			{Path: matchingConf, Role: "matching", Action: plan.Remove, Effect: render.HotReload},
		},
		Roles: []plan.RoleChange{
			{Role: "frontend", Action: plan.Keep, HotReload: true},
			{Role: "history", Action: plan.Keep, Restart: true},
		},
	}
	if !reflect.DeepEqual(got.Plan, want) {
		t.Errorf("plan\n got %+v\nwant %+v", got.Plan, want)
	}
	if got.Name != "vps-01" || got.Index != 0 || len(got.Undo) != 5 {
		t.Errorf("target %s #%d, undoing %d changes", got.Name, got.Index, len(got.Undo))
	}
}

// TestRollback: a rollback restores instead of writing: what restarted nothing at once, then
// history's files between its gates; the record says what it undid, reversed, and that it
// is a rollback. Undoing that record plans the same steps, the actions back as they were.
func TestRollback(t *testing.T) {
	c := newCluster("vps-01")
	a := applyOn(c, Undo(labNodes()[0].Node, 0, failedApply()))
	a.Restore, a.Record.Command = undone1, "rollback "+undone1
	if _, err := a.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	want := []string{"restore vps-01", "before history vps-01", "restore vps-01", "restart temporal@history.service vps-01", "gate history vps-01", "history vps-01"}
	if !slices.Equal(c.calls, want) {
		t.Errorf("calls %q\nwant %q", c.calls, want)
	}
	if want := []string{
		"vps-01: " + undone1 + " " + frontendDC + " " + stray + " " + matchingConf,
		"vps-01: " + undone1 + " " + historyConf + " " + unit,
	}; !slices.Equal(c.wrote, want) {
		t.Errorf("restored %q\nwant %q", c.wrote, want)
	}
	rec := c.records["vps-01"]
	if rec.RollbackOf != undone1 || rec.Command != "rollback "+undone1 || !slices.Equal(rec.Restarted, []string{"history"}) {
		t.Errorf("record %+v", rec)
	}
	wantChanges := []wire.Change{
		{Path: historyConf, Role: "history", Action: wire.ChangeUpdate, Effect: string(render.RestartRole), BeforeSHA256: "h1", AfterSHA256: "h0"},
		{Path: frontendDC, Role: "frontend", Action: wire.ChangeUpdate, Effect: string(render.Dynamic), BeforeSHA256: "f1", AfterSHA256: "f0"},
		{Path: unit, Action: wire.ChangeUpdate, Effect: string(render.RestartAll), BeforeSHA256: "u1", AfterSHA256: "u0"},
		{Path: stray, Action: wire.ChangeCreate},
		{Path: matchingConf, Role: "matching", Action: wire.ChangeRemove, Effect: string(render.RestartRole), BeforeSHA256: "m1"},
	}
	if !reflect.DeepEqual(rec.Changes, wantChanges) {
		t.Errorf("changes\n got %+v\nwant %+v", rec.Changes, wantChanges)
	}
	again := Undo(labNodes()[0].Node, 0, rec).Plan
	first := Undo(labNodes()[0].Node, 0, failedApply()).Plan
	for i, c := range failedApply().Changes {
		first.Files[i].Action = plan.Action(c.Action)
	}
	if !reflect.DeepEqual(again, first) {
		t.Errorf("the undo of the undo plans\n%+v\nwant\n%+v", again, first)
	}
}

// TestRollbackRestoresOnly: the records keep only the paths a restore changed.
func TestRollbackRestoresOnly(t *testing.T) {
	got := undone(failedApply().Changes, []string{historyConf}, []string{matchingConf})
	if len(got) != 2 || got[0].Path != historyConf || got[1].Path != matchingConf || got[1].Action != wire.ChangeRemove {
		t.Errorf("undone %+v", got)
	}
}
