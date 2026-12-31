package migration

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
)

// All inspection, DDL and metadata writes use the connection owning the lock.
// SQLite and Postgres use one outer transaction. MySQL DDL commits implicitly,
// so it uses a named session lock and a resumable pending revision.
type session struct {
	entsql.Conn
	kind string
}

func (s session) Dialect() string                        { return s.kind }
func (s session) Close() error                           { return nil }
func (s session) Tx(context.Context) (dialect.Tx, error) { return dialect.NopTx(s), nil }

func discard(c *sql.Conn) { _ = c.Raw(func(any) error { return driver.ErrBadConn }) }
func sqliteBusy(err error) bool {
	var busy interface{ Code() int }
	return errors.As(err, &busy) && busy.Code()&255 == 5
}

func locked(ctx context.Context, c *sql.Conn, kind, module string, wait time.Duration, fn func() error) (err error) {
	lockCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	// Cleanup must still run if the operation context was cancelled.
	cleanup := func(query string, args ...any) error {
		end, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		_, e := c.ExecContext(end, query, args...)
		if e != nil {
			discard(c)
		}
		return e
	}
	if kind == dialect.MySQL {
		var db string
		if err = c.QueryRowContext(ctx, "SELECT DATABASE()").Scan(&db); err != nil {
			return err
		}
		key := digest([]string{"simple-admin", db, module})
		var ok int
		if err = c.QueryRowContext(lockCtx, "SELECT GET_LOCK(?, ?)", key, int(wait.Seconds())+1).Scan(&ok); err != nil {
			discard(c)
			return err
		}
		if ok != 1 {
			return errors.New("migration lock unavailable")
		}
		defer func() {
			end, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			var released int
			e := c.QueryRowContext(end, "SELECT RELEASE_LOCK(?)", key).Scan(&released)
			if e != nil || released != 1 {
				discard(c)
				err = errors.Join(err, errors.New("migration lock release failed"), e)
			}
		}()
		return fn()
	}
	switch kind {
	case dialect.Postgres:
		if _, err = c.ExecContext(ctx, "BEGIN"); err != nil {
			discard(c)
			return err
		}
	case dialect.SQLite:
		var fk int
		if err = c.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil {
			return err
		}
		if fk == 0 {
			if _, err = c.ExecContext(ctx, "PRAGMA foreign_keys = ON"); err != nil {
				return err
			}
			defer func() { err = errors.Join(err, cleanup("PRAGMA foreign_keys = OFF")) }()
		}
		for {
			_, err = c.ExecContext(lockCtx, "BEGIN IMMEDIATE")
			if err == nil {
				break
			}
			if !sqliteBusy(err) {
				if lockCtx.Err() != nil {
					discard(c)
				}
				return err
			}
			select {
			case <-lockCtx.Done():
				return lockCtx.Err()
			case <-time.After(40 * time.Millisecond):
			}
		}
	default:
		return fmt.Errorf("unsupported dialect %s", kind)
	}
	committed := false
	defer func() {
		if !committed {
			err = errors.Join(err, cleanup("ROLLBACK"))
		}
	}()
	if kind == dialect.Postgres {
		if _, err = c.ExecContext(lockCtx, "SELECT pg_advisory_xact_lock(hashtext('simple-admin'),hashtext($1))", module); err != nil {
			return err
		}
	}
	if err = fn(); err != nil {
		return err
	}
	_, err = c.ExecContext(ctx, "COMMIT")
	for kind == dialect.SQLite && sqliteBusy(err) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
		_, err = c.ExecContext(ctx, "COMMIT")
	}
	committed = err == nil
	return err
}
