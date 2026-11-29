package rollout

import (
	"context"

	"github.com/2SSK/tops/internal/datastore/postgres"
	"github.com/2SSK/tops/internal/release"
	"github.com/2SSK/tops/internal/secret"
	"github.com/2SSK/tops/internal/spec"
	"github.com/2SSK/tops/internal/wire"
)

// Releases resolves a release for a node's arch: *release.Fetcher.
type Releases interface {
	Resolve(ctx context.Context, kind release.Kind, version, arch string) (wire.Download, error)
}

// Stages is the stage request for each of arches: the temporal user, and the spec's server
// and CLI releases for that arch. Each arch is resolved once, however many does have it.
func Stages(ctx context.Context, r Releases, t spec.Temporal, arches []string) (map[string]wire.Stage, error) {
	stages := map[string]wire.Stage{}
	for _, arch := range arches {
		if _, ok := stages[arch]; ok {
			continue
		}
		server, err := r.Resolve(ctx, release.Server, t.Version, arch)
		if err != nil {
			return nil, err
		}
		cli, err := r.Resolve(ctx, release.CLI, t.CLI, arch)
		if err != nil {
			return nil, err
		}
		stages[arch] = wire.Stage{User: true, Releases: []wire.Download{server, cli}}
	}
	return stages, nil
}

// schemas is the schema, embedded in temporal-sql-tool, that versions each database.
var schemas = []wire.SchemaTarget{
	{Database: postgres.Persistence, SchemaName: "postgresql/v12/temporal"},
	{Database: postgres.Visibility, SchemaName: "postgresql/v12/visibility"},
}

// Schema is the schema step on the spec's store with version's temporal-sql-tool: both
// databases, created where the store has none, then set up and migrated.
func Schema(version string, pg spec.Postgres, password secret.Value, s postgres.Store) wire.Schema {
	targets := make([]wire.SchemaTarget, len(schemas))
	for i, t := range schemas {
		_, exists := s.Owners[t.Database]
		t.Create = !exists
		targets[i] = t
	}
	return wire.Schema{
		Release:       version,
		Host:          pg.Host,
		Port:          pg.Port,
		User:          pg.User,
		Password:      password.Reveal(),
		TLS:           pg.TLS,
		AdminDatabase: pg.AdminDatabase,
		Targets:       targets,
	}
}
