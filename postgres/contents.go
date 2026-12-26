package postgres

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Contents is what the database holds, by predicate of Dgraph.
type Contents struct {
	Bytes  map[string]int64 // on disk, the indexes included; an estimation
	MaxUID int64
}

const (
	contentsAge = time.Minute
	sampled     = 1024 // pages of a table that are read to know the share of each column
)

// Contents measures the database. The answer is kept for a minute.
func (s *Store) Contents(ctx context.Context) (*Contents, error) {
	s.contents.Lock()
	defer s.contents.Unlock()
	if s.contents.last != nil && s.contents.layout == s.Layout && time.Since(s.contents.at) < contentsAge {
		return s.contents.last, nil
	}
	c, err := s.measure(ctx)
	if err == nil {
		s.contents.last, s.contents.at, s.contents.layout = c, time.Now(), s.Layout
	}
	return c, err
}

func (s *Store) measure(ctx context.Context) (*Contents, error) {
	c := &Contents{Bytes: map[string]int64{}}
	if err := s.Pool.QueryRow(ctx, "SELECT last_value FROM uid_seq").Scan(&c.MaxUID); err != nil {
		return nil, err
	}
	type size struct{ rows, indexes, pages int64 }
	sizes := map[string]size{} // with what was set aside
	rows, err := s.Pool.Query(ctx, `SELECT relname, pg_table_size(oid), pg_indexes_size(oid), pg_relation_size(oid) / 8192
FROM pg_class WHERE relnamespace = 'public'::regnamespace AND relkind = 'r'`)
	if err != nil {
		return nil, err
	}
	var name string
	var z size
	if _, err := pgx.ForEachRow(rows, []any{&name, &z.rows, &z.indexes, &z.pages}, func() error {
		sizes[name] = z
		return nil
	}); err != nil {
		return nil, err
	}
	columns := map[string]map[string]int64{} // the indexes of each column
	rows, err = s.Pool.Query(ctx, `SELECT c.relname, a.attname, sum(pg_relation_size(i.indexrelid))::bigint FROM pg_index i
JOIN pg_class c ON c.oid = i.indrelid JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = i.indkey[0]
WHERE c.relnamespace = 'public'::regnamespace AND NOT i.indisprimary GROUP BY 1, 2`)
	if err != nil {
		return nil, err
	}
	var col string
	var n int64
	if _, err := pgx.ForEachRow(rows, []any{&name, &col, &n}, func() error {
		if columns[name] == nil {
			columns[name] = map[string]int64{}
		}
		columns[name][col] = n
		return nil
	}); err != nil {
		return nil, err
	}

	var b pgx.Batch
	for _, t := range s.Tables() {
		z := sizes[t.Name]
		if t.Link != nil {
			c.Bytes[t.Link.Predicate] += z.rows + z.indexes
			if t.Link.Inverse != nil {
				c.Bytes[t.Link.Inverse.Predicate] += 0 // the same rows
			}
			continue
		}
		for _, f := range t.Type.Fields {
			if f.Predicate != "" && f.Coalesce == nil && !f.Reverse {
				c.Bytes[f.Predicate] += 0
			}
		}
		if len(t.Columns) == 0 {
			continue
		}
		sums := make([]string, len(t.Columns))
		for i, col := range t.Columns {
			// the size as it is stored: it does not read the long values, that are in another place
			sums[i] = "coalesce(sum(pg_column_size(" + quote(col.Name) + ")), 0)"
		}
		sql := "SELECT ARRAY[" + strings.Join(sums, ", ") + "]::bigint[] FROM " + quote(t.Name)
		if z.pages > sampled {
			sql += fmt.Sprintf(" TABLESAMPLE SYSTEM (%f)", 100*float64(sampled)/float64(z.pages))
		}
		b.Queue(sql).QueryRow(func(row pgx.Row) error {
			var parts []int64
			if err := row.Scan(&parts); err != nil {
				return err
			}
			total := int64(1)
			for _, p := range parts {
				total += p
			}
			for i, col := range t.Columns {
				share := int64(float64(z.rows) * float64(parts[i]) / float64(total))
				c.Bytes[col.Field.Predicate] += share + columns[t.Name][col.Name]
			}
			return nil
		})
	}
	return c, s.Pool.SendBatch(ctx, &b).Close()
}
