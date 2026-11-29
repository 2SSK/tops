package rollout

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/2SSK/tops/internal/datastore/postgres"
	"github.com/2SSK/tops/internal/release"
	"github.com/2SSK/tops/internal/secret"
	"github.com/2SSK/tops/internal/spec"
	"github.com/2SSK/tops/internal/wire"
)

// releases resolves every kind, version and arch to a download that names them, and counts
// the calls. fail makes one kind fail.
type releases struct {
	calls int
	fail  release.Kind
}

func (r *releases) Resolve(_ context.Context, kind release.Kind, version, arch string) (wire.Download, error) {
	r.calls++
	if kind == r.fail {
		return wire.Download{}, errors.New("no checksums.txt")
	}
	return wire.Download{Kind: string(kind), Version: version, URL: "https://github.test/" + string(kind) + "_" + version + "_" + arch}, nil
}

// The fetcher is what bootstrap resolves with.
var _ Releases = release.Fetcher{}

var lab131 = spec.Temporal{Version: "1.31.3", CLI: "1.10.0"}

// TestStages: one request per arch, resolved once each, with the user and both releases.
func TestStages(t *testing.T) {
	r := &releases{}
	got, err := Stages(t.Context(), r, lab131, []string{"amd64", "arm64", "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]wire.Stage{
		"amd64": {User: true, Releases: []wire.Download{
			{Kind: "server", Version: "1.31.3", URL: "https://github.test/server_1.31.3_amd64"},
			{Kind: "cli", Version: "1.10.0", URL: "https://github.test/cli_1.10.0_amd64"}}},
		"arm64": {User: true, Releases: []wire.Download{
			{Kind: "server", Version: "1.31.3", URL: "https://github.test/server_1.31.3_arm64"},
			{Kind: "cli", Version: "1.10.0", URL: "https://github.test/cli_1.10.0_arm64"}}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Stages =\n%+v\nwant\n%+v", got, want)
	}
	if r.calls != 4 {
		t.Errorf("%d resolves for two arches, want 4: amd64 twice resolves once", r.calls)
	}
}

func TestStagesFail(t *testing.T) {
	for _, kind := range []release.Kind{release.Server, release.CLI} {
		if _, err := Stages(t.Context(), &releases{fail: kind}, lab131, []string{"amd64"}); err == nil {
			t.Errorf("%s fails to resolve: no error", kind)
		}
	}
}

// TestSchema: both databases with their schemas; only a missing one is created; the store's
// address and the password come from the spec and secrets.env.
func TestSchema(t *testing.T) {
	pg := spec.Postgres{Host: "vps-pg", Port: 5432, User: "temporal", TLS: true, AdminDatabase: "postgres"}
	got := Schema("1.31.3", pg, secret.New("pw"), empty())
	want := wire.Schema{Release: "1.31.3", Host: "vps-pg", Port: 5432, User: "temporal", Password: "pw", TLS: true, AdminDatabase: "postgres",
		Targets: []wire.SchemaTarget{
			{Database: "temporal", SchemaName: "postgresql/v12/temporal"},
			{Database: "temporal_visibility", SchemaName: "postgresql/v12/visibility", Create: true},
		}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Schema =\n%+v\nwant\n%+v", got, want)
	}
	if got := Schema("1.31.3", pg, secret.New("pw"), postgres.Store{}); !got.Targets[0].Create || !got.Targets[1].Create {
		t.Errorf("an empty store creates both: %+v", got.Targets)
	}
	if schemas[1].Create {
		t.Error("Schema changed the shared schemas table")
	}
}
