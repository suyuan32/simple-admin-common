package migration

import (
	"context"
	"fmt"
	"strings"

	"ariga.io/atlas/sql/migrate"
	atlas "ariga.io/atlas/sql/schema"
	"entgo.io/ent/dialect"
	"entgo.io/ent/dialect/sql/schema"
)

// Inspect the whole diff before executing any changes. Ent's default drop
// filters preserve unmanaged columns and indexes on existing installations.
func safe(next schema.Differ) schema.Differ {
	return schema.DiffFunc(func(from, to *atlas.Schema) ([]atlas.Change, error) {
		changes, err := next.Diff(from, to)
		if err != nil {
			return nil, err
		}
		for _, change := range changes {
			switch c := change.(type) {
			case *atlas.AddTable:
			case *atlas.ModifyTable:
				for _, op := range c.Changes {
					column, ok := op.(*atlas.AddColumn)
					if !ok || !column.C.Type.Null || column.C.Default != nil {
						return nil, fmt.Errorf("%w: table %s, %T", ErrManual, c.T.Name, op)
					}
				}
			default:
				return nil, fmt.Errorf("%w: %T", ErrManual, c)
			}
		}
		return changes, nil
	})
}

func apply(ctx context.Context, s session, tables []*schema.Table, begin func() error) error {
	started := false
	for pass := 0; pass < 2; pass++ {
		cloned, err := schema.CopyTables(tables)
		if err != nil {
			return err
		}
		for i, t := range cloned {
			t.Comment = tables[i].Comment
		}
		guard := func(next schema.Applier) schema.Applier {
			return schema.ApplyFunc(func(ctx context.Context, q dialect.ExecQuerier, p *migrate.Plan) error {
				if pass != 0 {
					return fmt.Errorf("%w: schema did not converge", ErrManual)
				}
				// SQLite can implement ALTER by rebuilding a table. Never execute such a plan.
				for _, stmt := range p.Changes {
					cmd := strings.ToUpper(strings.TrimSpace(stmt.Cmd))
					if !(strings.HasPrefix(cmd, "CREATE TABLE ") || strings.HasPrefix(cmd, "CREATE INDEX ") || strings.HasPrefix(cmd, "CREATE UNIQUE INDEX ") || strings.HasPrefix(cmd, "COMMENT ON ") || strings.HasPrefix(cmd, "ALTER TABLE ") && strings.Contains(cmd, " ADD COLUMN ")) {
						return fmt.Errorf("%w: unexpected DDL %s", ErrManual, stmt.Comment)
					}
				}
				if err := begin(); err != nil {
					return err
				}
				started = true
				return next.Apply(ctx, q, p)
			})
		}
		m, err := schema.NewMigrate(s, schema.WithForeignKeys(false), schema.WithDiffHook(safe), schema.WithApplyHook(guard))
		if err != nil {
			return err
		}
		if err = m.Create(ctx, cloned...); err != nil {
			return err
		}
		if !started {
			return begin()
		}
	}
	return nil
}
