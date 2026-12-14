package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	persistencespb "go.temporal.io/server/api/persistence/v1"
	"google.golang.org/protobuf/proto"
)

// Persistence and Visisbility are the datbases Temporal runs on, as server.yaml names them.
const (
	Persistence = "temporal"
	Visibility  = "temporal_visibility"
)

// Store is the store as bootstrap finds it, before it creates anything there.
type Store struct {
	Host      string
	User      string            // the spec's: tops reads as it, the schema tool and Temporal run as it
	CanCreate bool              // User may create databases: CREATEDB, or superuser
	Owners    map[string]string // Persistence and Visibility, those that exist: database -> owning role
	Clusters  map[string]string // cluster_metadata_info: each cluster's id by its name; none until Temporal first starts
}

const (
	createQuery  = `SELECT rolcreatedb OR rolsuper FROM pg_roles WHERE rolname = current_user`
	ownersQuery  = `SELECT datname, pg_get_userbyid(datdba) FROM pg_database WHERE datname = ANY($1)`
	tableQuery   = `SELECT to_regclass('cluster_metadata_info') IS NOT NULL`
	clusterQuery = `SELECT cluster_name, data, data_encoding FROM cluster_metadata_info`
)

// Read reads, through the admin database, whether the user may create databases and who
// owns Temporal's; then, when the user owns Persistence and its schema is set up, the
// clusters it holds.
func Read(ctx context.Context, c Config) (Store, error) {
	s := Store{Host: c.Host, User: c.User, Owners: map[string]string{}}
	conn, err := open(ctx, c)
	if err != nil {
		return Store{}, err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	if err := conn.QueryRow(ctx, createQuery).Scan(&s.CanCreate); err != nil {
		return Store{}, fmt.Errorf("read the privileges of %s on %s: %w", c.User, c.Host, err)
	}
	rows, err := conn.Query(ctx, ownersQuery, []string{Persistence, Visibility})
	if err != nil {
		return Store{}, fmt.Errorf("read the databases of %s: %w", c.Host, err)
	}
	var name, owner string
	if _, err := pgx.ForEachRow(rows, []any{&name, &owner}, func() error { s.Owners[name] = owner; return nil }); err != nil {
		return Store{}, fmt.Errorf("read the databases of %s: %w", c.Host, err)
	}
	if s.Owners[Persistence] != c.User {
		return s, nil // missing, or another role's: bootstrap refuses it before its clusters matter
	}
	if s.Clusters, err = clusters(ctx, c); err != nil {
		return Store{}, err
	}
	return s, nil
}

// clusters is the cluster Persistence records, each one's id by its name: none while its
// schema is not set up.
func clusters(ctx context.Context, c Config) (map[string]string, error) {
	c.Database = Persistence
	conn, err := open(ctx, c)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	var exists bool
	if err := conn.QueryRow(ctx, tableQuery).Scan(&exists); err != nil {
		return nil, fmt.Errorf("look for cluster_metadata_info on %s: %w", c.Host, err)
	}
	if !exists {
		return nil, nil
	}
	rows, err := conn.Query(ctx, clusterQuery)
	if err != nil {
		return nil, fmt.Errorf("read cluster_metadata_info on %s: %w", c.Host, err)
	}
	ids := map[string]string{}
	var name, encoding string
	var data []byte
	if _, err := pgx.ForEachRow(rows, []any{&name, &data, &encoding}, func() error {
		id, err := clusterID(data, encoding)
		ids[name] = id
		return err
	}); err != nil {
		return nil, fmt.Errorf("read cluster_metadata_info on %s: %w", c.Host, err)
	}
	return ids, nil
}

// clusterID is the cluster id in a cluster_metadata_info row's data: a ClusterMetadata,
// which Temporal writes as Proto3 (common/persistence/serialization).
func clusterID(data []byte, encoding string) (string, error) {
	if encoding != "Proto3" {
		return "", fmt.Errorf("data encoded as %q, want Proto3", encoding)
	}
	var m persistencespb.ClusterMetadata
	if err := proto.Unmarshal(data, &m); err != nil {
		return "", fmt.Errorf("decode cluster metadata: %w", err)
	}
	return m.GetClusterId(), nil
}

const (
	noDatabase   = "3D000" // invalid_catalog_name: the database does not exist
	versionTable = `SELECT to_regclass('schema_version') IS NOT NULL`
	versionQuery = `SELECT curr_version FROM schema_version WHERE version_partition = 0 AND db_name = $1`
)

// Schemas is the schema version of each of Temporal's databases that has one, as
// temporal-sql-tool recorded it in the database's schema_version. A database that does not
// exist, or is not versioned yet, has none.
func Schemas(ctx context.Context, c Config) (map[string]string, error) {
	versions := map[string]string{}
	for _, db := range []string{Persistence, Visibility} {
		c.Database = db
		v, err := schemaVersion(ctx, c)
		if err != nil {
			return nil, err
		}
		if v != "" {
			versions[db] = v
		}
	}
	return versions, nil
}

// schemaVersion is c.Database's schema version, "" when it has none.
func schemaVersion(ctx context.Context, c Config) (string, error) {
	conn, err := open(ctx, c)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == noDatabase {
		return "", nil // no such database
	}
	if err != nil {
		return "", err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	var exists bool
	if err := conn.QueryRow(ctx, versionTable).Scan(&exists); err != nil {
		return "", fmt.Errorf("look for schema_version in %s on %s: %w", c.Database, c.Host, err)
	}
	if !exists {
		return "", nil
	}
	var v string
	err = conn.QueryRow(ctx, versionQuery, c.Database).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read schema_version of %s on %s: %w", c.Database, c.Host, err)
	}
	return v, nil
}
