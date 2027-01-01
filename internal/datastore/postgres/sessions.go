package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Session is the sessions of the Temporal role in one database that are in one state and wait
// on one event, and how long the oldest of them has run its query.
type Session struct {
	Database      string
	State         string // active, idle, idle in transaction...
	WaitEventType string // Lock, IO, Client...; empty when it waits on nothing
	WaitEvent     string
	Count         int
	Oldest        time.Duration // since the oldest query_start; 0 when none started one
}

// sessionsQuery groups the role's client sessions but tops' own; pg_stat_activity shows a role
// all of its own sessions in full, so it needs no extension and no superuser. Background
// processes of a role that is also the server's superuser are not sessions.
const sessionsQuery = `SELECT coalesce(datname, ''),
	coalesce(state, ''), coalesce(wait_event_type, ''),
	coalesce(wait_event, ''), count(*)::int,
	coalesce(extract(epoch FROM max(now() - query_start)), 0)::float8
	FROM pg_stat_activity
	WHERE backend_type = 'client backend' AND usename = current_user AND pid <> pg_backend_pid()
	GROUP BY 1, 2, 3, 4 ORDER BY 1, 2, 3, 4`

// Sessions is the sessions of c's user, Temporal's role, as pg_stat_activity shows them now.
func Sessions(ctx context.Context, c Config) ([]Session, error) {
	conn, err := open(ctx, c)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	rows, err := conn.Query(ctx, sessionsQuery)
	if err != nil {
		return nil, fmt.Errorf("read the sessions of %s on %s: %w", c.User, c.Host, err)
	}
	var sessions []Session
	var s Session
	var seconds float64
	_, err = pgx.ForEachRow(rows, []any{&s.Database, &s.State, &s.WaitEventType, &s.WaitEvent, &s.Count, &seconds}, func() error {
		s.Oldest = time.Duration(seconds * float64(time.Second)).Round(time.Millisecond)
		sessions = append(sessions, s)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("read the sessions of %s on %s: %w", c.User, c.Host, err)
	}
	return sessions, nil
}
