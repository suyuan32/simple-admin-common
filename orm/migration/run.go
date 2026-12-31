package migration

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/go-sql-driver/mysql"
)

type options struct {
	check         bool
	timeout, wait time.Duration
}
type Option func(*options)

func WithCheckOnly() Option                  { return func(o *options) { o.check = true } }
func WithTimeout(d time.Duration) Option     { return func(o *options) { o.timeout = d } }
func WithLockTimeout(d time.Duration) Option { return func(o *options) { o.wait = d } }

func MustRun(d *entsql.Driver, m Manifest, opts ...Option) {
	if err := Run(context.Background(), d, m, opts...); err != nil {
		panic(err)
	}
}

// Run compares the embedded version to the module's current database revision.
// A matching version takes one primary-key lookup and no metadata writes.
func Run(ctx context.Context, d *entsql.Driver, m Manifest, opts ...Option) error {
	o := options{timeout: 10 * time.Minute, wait: 2 * time.Minute}
	for _, opt := range opts {
		opt(&o)
	}
	if o.timeout <= 0 || o.wait <= 0 {
		return errors.New("migration timeouts must be positive")
	}
	h, err := m.validate()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	c, err := d.DB().Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	db := store{c, d.Dialect(), h}
	if db.kind != dialect.SQLite && db.kind != dialect.MySQL && db.kind != dialect.Postgres {
		return fmt.Errorf("unsupported migration dialect %s", db.kind)
	}
	state, err := db.read(ctx)
	if db.kind == dialect.SQLite {
		until := time.Now().Add(o.wait)
		for sqliteBusy(err) && time.Now().Before(until) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(20 * time.Millisecond):
			}
			state, err = db.read(ctx)
		}
	}
	if err != nil {
		return err
	}
	if state.revision == h.head().Revision && state.pending == "" {
		return nil
	}
	if o.check {
		if err = db.compare(ctx, state); err != nil {
			return err
		}
		return ErrPending
	}
	// Serialize metadata bootstrap across modules sharing a physical database.
	return locked(ctx, c, db.kind, "schema", o.wait, func() error {
		if db.kind == dialect.Postgres && state.version == 0 {
			if err := db.bootstrap(ctx); err != nil {
				return err
			}
		}
		current, err := db.read(ctx)
		if err != nil {
			return err
		}
		if err = db.compare(ctx, current); err != nil {
			return err
		}
		if current.revision == h.head().Revision {
			return nil
		}
		s := session{entsql.Conn{ExecQuerier: c}, db.kind}
		if err = apply(ctx, s, m.Tables, func() error { return db.begin(ctx, current) }); err != nil {
			return fmt.Errorf("%s revision %d: %w", h.Module, h.head().Version, err)
		}
		return db.finish(ctx, current)
	})
}

type store struct {
	c    *sql.Conn
	kind string
	h    history
}
type state struct {
	revision, pending string
	version           int
}

func (db store) bind(q string) string {
	if db.kind == dialect.Postgres {
		for i := 1; strings.Contains(q, "?"); i++ {
			q = strings.Replace(q, "?", fmt.Sprintf("$%d", i), 1)
		}
	}
	return q
}

func (db store) read(ctx context.Context) (state, error) {
	var s state
	err := db.c.QueryRowContext(ctx, db.bind("SELECT revision,pending,version FROM sys_schema_versions WHERE module=?"), db.h.Module).Scan(&s.revision, &s.pending, &s.version)
	if errors.Is(err, sql.ErrNoRows) || missingTable(err, db.kind) {
		return state{}, nil
	}
	if err == nil && (s.version < 0 || (s.version == 0) != (s.revision == "") || (s.version == 0 && s.pending == "") || (s.revision == db.h.head().Revision && s.version != db.h.head().Version)) {
		return s, ErrDiverged
	}
	return s, err
}
func missingTable(err error, kind string) bool {
	if err == nil {
		return false
	}
	var my *mysql.MySQLError
	var pg interface{ SQLState() string }
	switch kind {
	case dialect.MySQL:
		return errors.As(err, &my) && my.Number == 1146
	case dialect.Postgres:
		return errors.As(err, &pg) && pg.SQLState() == "42P01"
	case dialect.SQLite:
		return strings.Contains(err.Error(), "no such table: sys_schema_versions")
	}
	return false
}
func (db store) compare(ctx context.Context, s state) error {
	target := db.h.head()
	if s.pending != "" && s.pending != target.Revision {
		return fmt.Errorf("%w: unfinished revision %s", ErrPending, s.pending)
	}
	if s.version == 0 {
		return nil
	}
	if s.version > target.Version {
		var ancestor string
		err := db.c.QueryRowContext(ctx, db.bind("SELECT revision FROM sys_schema_migrations WHERE module=? AND version=?"), db.h.Module, target.Version).Scan(&ancestor)
		if err != nil {
			return err
		}
		if ancestor == target.Revision {
			return ErrAhead
		}
		return ErrDiverged
	}
	if db.h.Steps[s.version-1].Revision != s.revision {
		return ErrDiverged
	}
	return nil
}

func (db store) bootstrap(ctx context.Context) error {
	for _, ddl := range []string{
		"CREATE TABLE IF NOT EXISTS sys_schema_versions (module VARCHAR(63) PRIMARY KEY, revision VARCHAR(64) NOT NULL, pending VARCHAR(64) NOT NULL, version BIGINT NOT NULL)",
		"CREATE TABLE IF NOT EXISTS sys_schema_migrations (module VARCHAR(63) NOT NULL, version BIGINT NOT NULL, revision VARCHAR(64) NOT NULL, parent_revision VARCHAR(64) NOT NULL, schema_hash VARCHAR(64) NOT NULL, recorded_at BIGINT NOT NULL, PRIMARY KEY(module,version))",
	} {
		if _, err := db.c.ExecContext(ctx, ddl); err != nil {
			return err
		}
	}
	return nil
}
func (db store) begin(ctx context.Context, s state) error {
	if s.version == 0 {
		if err := db.bootstrap(ctx); err != nil {
			return err
		}
	} else {
		var rev string
		if err := db.c.QueryRowContext(ctx, db.bind("SELECT revision FROM sys_schema_migrations WHERE module=? AND version=?"), db.h.Module, s.version).Scan(&rev); err != nil {
			return err
		}
		if rev != s.revision {
			return ErrDiverged
		}
	}
	if s.pending != "" {
		return nil
	}
	head := db.h.head()
	if s.version == 0 {
		_, err := db.c.ExecContext(ctx, db.bind("INSERT INTO sys_schema_versions(module,revision,pending,version) VALUES (?,'',?,0)"), db.h.Module, head.Revision)
		return err
	}
	_, err := db.c.ExecContext(ctx, db.bind("UPDATE sys_schema_versions SET pending=? WHERE module=?"), head.Revision, db.h.Module)
	return err
}

func (db store) finish(ctx context.Context, s state) (err error) {
	// DDL has finished. Commit MySQL lineage and the current pointer together.
	if db.kind == dialect.MySQL {
		if _, err = db.c.ExecContext(ctx, "START TRANSACTION"); err != nil {
			return err
		}
		defer func() {
			if err != nil {
				discard(db.c)
			}
		}()
	}
	for _, r := range db.h.Steps[s.version:] {
		_, err = db.c.ExecContext(ctx, db.bind("INSERT INTO sys_schema_migrations(module,version,revision,parent_revision,schema_hash,recorded_at) VALUES (?,?,?,?,?,?)"), db.h.Module, r.Version, r.Revision, r.Parent, r.SchemaHash, time.Now().UnixMilli())
		if err != nil {
			return err
		}
	}
	r := db.h.head()
	res, err := db.c.ExecContext(ctx, db.bind("UPDATE sys_schema_versions SET revision=?,version=?,pending='' WHERE module=? AND pending=?"), r.Revision, r.Version, db.h.Module, r.Revision)
	if err != nil {
		return err
	}
	if n, e := res.RowsAffected(); e != nil || n != 1 {
		return errors.New("migration pointer changed")
	}
	if db.kind == dialect.MySQL {
		_, err = db.c.ExecContext(ctx, "COMMIT")
	}
	return err
}
