package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/2SSK/tops/internal/cluster"
	"github.com/2SSK/tops/internal/spec"
	"github.com/2SSK/tops/internal/term"
)

const day = 24 * time.Hour

// listedLab is the lab's namespaces as a frontend lists them after bootstrap, by name.
var listedLab = []cluster.Namespace{
	{Name: "default", State: "registered", Retention: 3 * day},
	{Name: "drills", State: "registered", Retention: day},
	{Name: "temporal-system", State: "registered", Retention: 7 * day},
}

// TestNamespaceRows: the spec's namespaces first, in spec order, each with what ns ensure
// would change; then the others by name, temporal-system as system and the rest unmanaged,
// never with a change.
func TestNamespaceRows(t *testing.T) {
	want := []spec.Namespace{{Name: "default", Retention: "48h"}, {Name: "perf", Retention: "12h"}, {Name: "drills", Retention: "24h"}}
	listed := append(slices.Clone(listedLab), cluster.Namespace{Name: "billing", State: "registered", Retention: 30 * day})
	got := namespaceRows(want, listed)
	exp := []namespaceRow{
		{Name: "default", State: "registered", RetentionMs: (3 * day).Milliseconds(), Managed: "spec", Change: &namespaceChange{Action: "update", RetentionMs: (2 * day).Milliseconds()}},
		{Name: "perf", Managed: "spec", Change: &namespaceChange{Action: "create", RetentionMs: (12 * time.Hour).Milliseconds()}},
		{Name: "drills", State: "registered", RetentionMs: day.Milliseconds(), Managed: "spec"},
		{Name: "temporal-system", State: "registered", RetentionMs: (7 * day).Milliseconds(), Managed: "system"},
		{Name: "billing", State: "registered", RetentionMs: (30 * day).Milliseconds(), Managed: "unmanaged"},
	}
	if !reflect.DeepEqual(got, exp) {
		t.Errorf("rows:\n%+v\nwant\n%+v", got, exp)
	}
}

func nsDoc(rows []namespaceRow) *namespacesDocument {
	return &namespacesDocument{Kind: "Namespaces", TopsVersion: "0.3.0", Env: "lab", Cluster: "tops-e2e", Through: "vps-01", Namespaces: rows}
}

// TestNamespacesPage: the lab as the spec says; and with default to shorten, perf to create
// and an unmanaged namespace, with the command that applies them.
func TestNamespacesPage(t *testing.T) {
	zero, twelve, two := int64(0), int64(12), int64(2)
	inPlace := namespaceRows([]spec.Namespace{{Name: "default", Retention: "72h"}, {Name: "drills", Retention: "24h"}}, listedLab)
	for i := range inPlace {
		inPlace[i].Running = &zero
	}
	inPlace[2].Running = &two
	pending := namespaceRows(
		[]spec.Namespace{{Name: "default", Retention: "48h"}, {Name: "perf", Retention: "12h"}, {Name: "drills", Retention: "24h"}},
		append(slices.Clone(listedLab), cluster.Namespace{Name: "billing", State: "registered", Retention: 30 * day}))
	pending[0].Running, pending[2].Running, pending[3].Running, pending[4].Running = &twelve, &zero, &two, &zero
	for name, rows := range map[string][]namespaceRow{"in-place.txt": inPlace, "pending.txt": pending} {
		checkGolden(t, "testdata/ns", name, namespacesPage(nsDoc(rows), term.Style{Unicode: true}))
	}
}

// TestNamespacesJSON: one Namespaces document; a namespace not created has no running count
// and says what ns ensure would do.
func TestNamespacesJSON(t *testing.T) {
	var b bytes.Buffer
	rows := namespaceRows([]spec.Namespace{{Name: "perf", Retention: "12h"}}, nil)
	if err := term.WriteJSON(&b, nsDoc(rows)); err != nil {
		t.Fatal(err)
	}
	want := `{"kind":"Namespaces","topsVersion":"0.3.0","env":"lab","cluster":"tops-e2e","through":"vps-01",` +
		`"namespaces":[{"name":"perf","state":"","retentionMs":0,"managed":"spec","change":{"action":"create","retentionMs":43200000}}]}`
	var got, exp any
	if err := json.Unmarshal(b.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal([]byte(want), &exp)
	if !reflect.DeepEqual(got, exp) {
		t.Errorf("document %s\nwant     %s", b.String(), want)
	}
}

// TestListNamespacesNone: when no frontend answers, ns list is unhealthy.unreachable (exit 5)
// with why each failed.
func TestListNamespacesNone(t *testing.T) {
	_, _, err := listNamespaces(t.Context(), cluster.New(nil), []string{"vps-01", "vps-02"})
	var ue *term.UserError
	if !errors.As(err, &ue) || ue.Code != "unhealthy.unreachable" || term.ExitCode(err) != 5 || !bytes.Contains([]byte(ue.Why), []byte("vps-02")) {
		t.Errorf("err = %#v", err)
	}
}
