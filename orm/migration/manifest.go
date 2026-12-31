// Package migration provides opt-in, additive Ent migrations. Importing this
// package has no database side effects. Foreign keys are unmanaged.
package migration

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"entgo.io/ent/dialect/sql/schema"
)

const format = 1

var moduleName = regexp.MustCompile("^[a-z][a-z0-9_-]{0,62}$")

var (
	ErrManual   = errors.New("migration requires manual review")
	ErrAhead    = errors.New("database is newer than the application")
	ErrDiverged = errors.New("database and application histories diverged")
	ErrPending  = errors.New("migration pending")
)

// Manifest pairs the generated lineage with the actual compiled Ent tables.
type Manifest struct {
	Data   []byte
	Tables []*schema.Table
}

type step struct {
	Version    int
	Parent     string
	SchemaHash string
	Revision   string
}

type history struct {
	Format int
	Module string
	Steps  []step
	// Only the latest snapshot is needed to detect removals during generation.
	Objects map[string]string
}

func (h history) head() step { return h.Steps[len(h.Steps)-1] }

func digest(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	} // callers pass only JSON primitives
	return fmt.Sprintf("%x", sha256.Sum256(b))
}
func revision(module string, parent, hash string) string {
	return digest([]any{format, module, parent, hash})
}
func parse(data []byte) (history, error) {
	var h history
	if err := json.Unmarshal(data, &h); err != nil {
		return h, err
	}
	if h.Format != format || !moduleName.MatchString(h.Module) || len(h.Steps) == 0 {
		return h, errors.New("invalid migration manifest")
	}
	parent := ""
	for i, s := range h.Steps {
		if s.Version != i+1 || s.Parent != parent || s.Revision != revision(h.Module, parent, s.SchemaHash) {
			return h, fmt.Errorf("broken revision chain at %d", i+1)
		}
		parent = s.Revision
	}
	if digest(h.Objects) != h.head().SchemaHash {
		return h, errors.New("snapshot does not match revision")
	}
	return h, nil
}

func names(cols []*schema.Column) []string {
	result := make([]string, len(cols))
	for i, c := range cols {
		result[i] = c.Name
	}
	return result
}

// Snapshot the generated SQL model, not Go source text. JSON map keys sort
// deterministically. Composite key positions and SQL expressions are significant.
func snapshot(tables []*schema.Table) (map[string]string, error) {
	if len(tables) == 0 {
		return nil, errors.New("empty Ent schema")
	}
	out := map[string]string{}
	add := func(key string, v any) error {
		if _, ok := out[key]; ok {
			return fmt.Errorf("duplicate object %s", key)
		}
		b, err := json.Marshal(v)
		if err != nil {
			return fmt.Errorf("%s: %w", key, err)
		}
		out[key] = fmt.Sprintf("%x", sha256.Sum256(b))
		return nil
	}
	for _, t := range tables {
		if t == nil || t.Name == "" || t.Schema != "" || t.View || strings.HasPrefix(strings.ToLower(t.Name), "sys_schema_") {
			return nil, fmt.Errorf("%w: unsupported or reserved table", ErrManual)
		}
		if err := add("table:"+t.Name, []any{names(t.PrimaryKey), t.Annotation}); err != nil {
			return nil, err
		}
		for _, c := range t.Columns {
			col := *c
			col.Comment = ""
			col.Key = "" // Ent sets this during migration. Primary keys are recorded above.
			if err := add("column:"+t.Name+"."+c.Name, []any{col, fmt.Sprintf("%T", col.Default)}); err != nil {
				return nil, err
			}
		}
		for _, idx := range t.Indexes {
			if err := add("index:"+t.Name+"."+idx.Name, []any{idx.Unique, names(idx.Columns), idx.Annotation}); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// Generate returns the same bytes for an unchanged schema. Published history
// is append-only. Unknown, modified or removed objects require manual review.
func Generate(module string, tables []*schema.Table, previous []byte) ([]byte, error) {
	if !moduleName.MatchString(module) {
		return nil, fmt.Errorf("invalid module %q", module)
	}
	objects, err := snapshot(tables)
	if err != nil {
		return nil, err
	}
	h := history{Format: format, Module: module}
	parent := ""
	hash := digest(objects)
	if previous != nil {
		h, err = parse(previous)
		if err != nil {
			return nil, err
		}
		if h.Module != module {
			return nil, fmt.Errorf("module mismatch: %s", h.Module)
		}
		if h.head().SchemaHash == hash {
			return previous, nil
		}
		for k, v := range h.Objects {
			if objects[k] != v {
				return nil, fmt.Errorf("%w: changed or removed %s", ErrManual, k)
			}
		}
		parent = h.head().Revision
	}
	h.Steps = append(h.Steps, step{len(h.Steps) + 1, parent, hash, revision(module, parent, hash)})
	h.Objects = objects
	b, err := json.MarshalIndent(h, "", "  ")
	return append(b, '\n'), err
}
func (m Manifest) validate() (history, error) {
	h, err := parse(m.Data)
	if err != nil {
		return h, err
	}
	obj, err := snapshot(m.Tables)
	if err != nil {
		return h, err
	}
	if digest(obj) != h.head().SchemaHash {
		return h, errors.New("Ent schema changed: regenerate version manifest")
	}
	return h, nil
}
