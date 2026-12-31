package migration

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/schema"
	"entgo.io/ent/schema/field"
	_ "github.com/lib/pq"
	_ "modernc.org/sqlite"
)

func sample(name string, extras ...string) []*schema.Table {
	t := schema.NewTable(name)
	t.AddPrimary(&schema.Column{Name: "id", Type: field.TypeInt64, Increment: true})
	t.AddColumn(&schema.Column{Name: "nickname", Type: field.TypeString})
	for _, key := range extras {
		t.AddColumn(&schema.Column{Name: key, Type: field.TypeString, Nullable: true})
	}
	return []*schema.Table{t}
}
func build(t *testing.T, module string, previous Manifest, cols ...string) Manifest {
	t.Helper()
	tables := sample(module, cols...)
	data, err := Generate(module, tables, previous.Data)
	if err != nil {
		t.Fatal(err)
	}
	return Manifest{data, tables}
}
func TestManifest(t *testing.T) {
	v := build(t, "users", Manifest{}, "extra")
	cols := v.Tables[0].Columns
	cols[1], cols[2] = cols[2], cols[1]
	cols[2].Comment = "only docs"
	if data, err := Generate("users", v.Tables, v.Data); err != nil || !bytes.Equal(data, v.Data) {
		t.Fatal("unstable manifest", err)
	}
	cols[1].Nullable = false
	if _, err := Generate("users", v.Tables, v.Data); !errors.Is(err, ErrManual) {
		t.Fatal(err)
	}
	if _, err := v.validate(); err == nil {
		t.Fatal("stale manifest")
	}
	if _, err := Generate("users", sample("users"), v.Data); !errors.Is(err, ErrManual) {
		t.Fatal(err)
	}
	if _, err := Generate("users", sample("users"), []byte("{}")); err == nil {
		t.Fatal("corrupt manifest")
	}
}
func TestMigration(t *testing.T) {
	for _, kind := range []string{dialect.SQLite, dialect.Postgres, dialect.MySQL} {
		t.Run(kind, func(t *testing.T) {
			driver, dsn := kind, ""
			switch kind {
			case dialect.SQLite:
				driver = "sqlite"
				dsn = "file:" + filepath.ToSlash(filepath.Join(t.TempDir(), "test.db"))
			case dialect.Postgres:
				dsn = os.Getenv("MIGRATION_TEST_POSTGRES")
			case dialect.MySQL:
				dsn = os.Getenv("MIGRATION_TEST_MYSQL")
			}
			if dsn == "" {
				t.Skip("set a disposable test database DSN")
			}
			db, err := sql.Open(driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			name := fmt.Sprintf("users_%d", time.Now().UnixNano())
			d := entsql.OpenDB(kind, db)
			ctx := context.Background()
			run := func(m Manifest, opts ...Option) error { return Run(ctx, d, m, opts...) }
			v1 := build(t, name, Manifest{})
			v2 := build(t, name, v1, "history")
			v3 := build(t, name, v2, "history", "changed")
			if err := run(v1, WithCheckOnly()); !errors.Is(err, ErrPending) {
				t.Fatal("check", err)
			}
			const n = 6
			results := make(chan error, n)
			for i := 0; i < n; i++ {
				go func() { results <- run(v1) }()
			}
			for i := 0; i < n; i++ {
				if err := <-results; err != nil {
					t.Error("concurrent create", err)
				}
			}
			if t.Failed() {
				return
			}
			if _, err = db.Exec("INSERT INTO " + name + " (nickname) VALUES ('alice')"); err != nil {
				t.Fatal(err)
			}
			if _, err = db.Exec("ALTER TABLE " + name + " ADD COLUMN custom_value varchar(40)"); err != nil {
				t.Fatal(err)
			}
			if err := run(v3, WithCheckOnly()); !errors.Is(err, ErrPending) {
				t.Fatal("check pending", err)
			}
			for i := 0; i < n; i++ {
				go func() { results <- run(v3) }()
			}
			for i := 0; i < n; i++ {
				if err := <-results; err != nil {
					t.Error("concurrent upgrade", err)
				}
			}
			if t.Failed() {
				return
			}
			if err := run(v3, WithCheckOnly()); err != nil {
				t.Fatal(err)
			}
			// Simulate a process dying after committing part of a MySQL plan.
			// Only the exact pending revision may resume.
			next := build(t, name, v3, "history", "changed", "partial", "remaining")
			nh, err := next.validate()
			if err != nil {
				t.Fatal(err)
			}
			if _, err = db.Exec("UPDATE sys_schema_versions SET pending='" + nh.head().Revision + "' WHERE module='" + name + "'"); err != nil {
				t.Fatal(err)
			}
			if err = run(v3); !errors.Is(err, ErrPending) {
				t.Fatal("ignored pending migration", err)
			}
			coltype := map[string]string{dialect.MySQL: "varchar(255)", dialect.Postgres: "varchar", dialect.SQLite: "text"}[kind]
			if _, err = db.Exec("ALTER TABLE " + name + " ADD COLUMN partial " + coltype); err != nil {
				t.Fatal(err)
			}
			if err = run(next); err != nil {
				t.Fatal("could not resume", err)
			}
			if err := run(v2); !errors.Is(err, ErrAhead) {
				t.Fatal("downgrade", err)
			}
			if err := run(build(t, name, v1, "other")); !errors.Is(err, ErrDiverged) {
				t.Fatal("divergent", err)
			}
			var count int
			if err := db.QueryRow("SELECT count(*) FROM " + name + " WHERE nickname='alice' AND history IS NULL AND changed IS NULL AND custom_value IS NULL").Scan(&count); err != nil || count != 1 {
				t.Fatal("preserve rows", err)
			}
			if err := db.QueryRow("SELECT count(*) FROM sys_schema_migrations WHERE module='" + name + "'").Scan(&count); err != nil || count != 4 {
				t.Fatal("history", count, err)
			}
			bad := sample(name, "history", "changed", "partial", "remaining", "required")
			bad[0].Columns[6].Nullable = false
			data, err := Generate(name, bad, next.Data)
			if err != nil {
				t.Fatal(err)
			}
			if err := run(Manifest{data, bad}); !errors.Is(err, ErrManual) {
				t.Fatal("unsafe upgrade", err)
			}
			if err := run(next); err != nil {
				t.Fatal(err)
			}
			// Legacy database without metadata for the module.
			other := name + "_old"
			// Create an unversioned Ent table using the old service's settings.
			db.SetMaxOpenConns(1)
			if kind == dialect.SQLite {
				if _, err = db.Exec("PRAGMA foreign_keys=ON"); err != nil {
					t.Fatal(err)
				}
			}
			old, err := schema.NewMigrate(d, schema.WithForeignKeys(false))
			if err != nil {
				t.Fatal(err)
			}
			if err = old.Create(ctx, sample(other)...); err != nil {
				t.Fatal(err)
			}
			legacy := build(t, other, Manifest{}, "added")
			if err := run(legacy); err != nil {
				t.Fatal("baseline", err)
			}
		})
	}
}
