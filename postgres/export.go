package postgres

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/livetocode/kumigraph/anonymize"
	"github.com/livetocode/kumigraph/model"
)

// Exported counts what Export wrote.
type Exported struct {
	Nodes, Triples int64
	// Aside are the tables and the columns that the schema does not have any more. They are not in the export: the
	// database does not know their predicates.
	Aside []string
	// Mails counts the values that an anonymized export keeps with a mail address in them, by field.
	Mails map[string]int
	// Unseen are the keys of the rules that no text had.
	Unseen []string
}

// Export writes the whole database in the format of dgraph export, rdf or json, as it is at one moment. Load reads the
// first one again, and Dgraph both. plan says what to leave out or to change, nil for nothing.
func (s *Store) Export(ctx context.Context, out io.Writer, format string, plan *anonymize.Plan) (*Exported, error) {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // it only reads
	b := bufio.NewWriterSize(out, 1<<16)
	e := &exporter{out: b, json: format == "json", plan: plan}
	if e.json {
		_, _ = b.WriteString("[\n") // a bufio.Writer keeps its error for Flush
	}
	r := &Exported{}
	for _, t := range s.Tables() {
		if t.Type == nil || plan != nil && plan.Type(t.Type) {
			continue
		}
		n, err := e.nodes(ctx, tx, t, false, "")
		if err != nil {
			return nil, fmt.Errorf("exporting %s: %w", t.Name, err)
		}
		r.Nodes += n
		for _, f := range t.Type.Fields {
			if f.Kind != model.Link || f.Reverse {
				continue
			}
			pairs := s.pairs(f)
			if plan != nil {
				if plan.Relation(f) {
					continue
				}
				for _, t := range plan.Without(f) {
					pairs = fmt.Sprintf("SELECT src, dst FROM (%s) p WHERE NOT EXISTS (SELECT 1 FROM %s x WHERE x.uid = p.dst)", pairs, quote(t.Name))
				}
			}
			if err := e.pairs(ctx, tx, f, pairs); err != nil {
				return nil, fmt.Errorf("exporting %s: %w", f, err)
			}
		}
	}
	if e.json {
		_, _ = b.WriteString("\n]\n")
	}
	r.Triples = e.triples
	if plan != nil {
		r.Mails, r.Unseen = plan.Mails, plan.Unseen()
	}
	rows, err := tx.Query(ctx, `SELECT c.relname || coalesce('.' || a.attname, '') FROM pg_class c
LEFT JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped AND a.attname LIKE '-%' AND c.relname NOT LIKE '-%'
WHERE c.relnamespace = 'public'::regnamespace AND c.relkind = 'r' AND (c.relname LIKE '-%' OR a.attname IS NOT NULL) ORDER BY 1`)
	if err != nil {
		return nil, err
	}
	if r.Aside, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
		return nil, err
	}
	return r, b.Flush()
}

type exporter struct {
	out     *bufio.Writer
	json    bool
	plan    *anonymize.Plan // or nil
	triples int64
	linked  map[int64]bool // the nodes that pairs wrote, unless it is nil
}

// nodes writes the types and the values of the nodes of t that where chooses, or only their @id.
func (e *exporter) nodes(ctx context.Context, tx pgx.Tx, t Table, onlyIDs bool, where string, args ...any) (n int64, err error) {
	names := []string{t.Type.DgraphName}
	for _, i := range t.Type.Interfaces {
		names = append(names, i.DgraphName)
	}
	cols, fields := []string{"uid"}, []*model.Field{}
	for _, c := range t.Columns {
		if c.Words != "" || c.Field.Kind == model.Link || onlyIDs && !c.Field.XID {
			continue
		}
		col := quote(c.Name)
		if c.Field.Geo != "" {
			col += "::text"
		}
		cols, fields = append(cols, col), append(fields, c.Field)
	}
	rows, err := tx.Query(ctx, "SELECT "+strings.Join(cols, ", ")+" FROM "+quote(t.Name)+where, args...)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	for rows.Next() {
		values, err := rows.Values()
		if err != nil {
			return n, err
		}
		n++
		uid := values[0].(int64)
		for _, name := range names {
			e.value(uid, "dgraph.type", "string", name)
		}
		for i, f := range fields {
			if e.plan != nil && e.plan.Drops(f) {
				if f.NonNull && !f.List && values[i+1] != nil {
					e.value(uid, f.Predicate, "string", "")
				}
				continue
			}
			switch v := values[i+1].(type) {
			case nil:
			case []any:
				if f.Embedding {
					e.value(uid, f.Predicate, "[]float32", vector(v))
					continue
				}
				for _, one := range v {
					if err := e.scalar(uid, f, one); err != nil {
						return n, err
					}
				}
			default:
				if err := e.scalar(uid, f, v); err != nil {
					return n, err
				}
			}
		}
	}
	return n, rows.Err()
}

func vector(l []any) string {
	var b strings.Builder
	for i, v := range l {
		if i > 0 {
			b.WriteByte(',')
		}
		f, _ := v.(float32)
		b.WriteString(strconv.FormatFloat(float64(f), 'f', -1, 32))
	}
	return "[" + b.String() + "]"
}

func (e *exporter) scalar(uid int64, f *model.Field, v any) error {
	switch v := v.(type) {
	case nil: // in a list
	case string:
		switch {
		case f.Geo != "":
			g, err := toGeoJSON(f.Geo, v)
			if err != nil {
				return err
			}
			e.value(uid, f.Predicate, "geojson", g)
		case f.Scalar == model.Password:
			e.value(uid, f.Predicate, "password", v)
		default:
			if e.plan != nil {
				v = e.plan.Text(f, v)
			}
			e.value(uid, f.Predicate, "string", v)
		}
	case int32:
		e.value(uid, f.Predicate, "int", strconv.FormatInt(int64(v), 10))
	case int64:
		e.value(uid, f.Predicate, "int", strconv.FormatInt(v, 10))
	case float64:
		e.value(uid, f.Predicate, "float", strconv.FormatFloat(v, 'G', -1, 64))
	case bool:
		e.value(uid, f.Predicate, "boolean", strconv.FormatBool(v))
	case time.Time:
		e.value(uid, f.Predicate, "dateTime", v.UTC().Format(time.RFC3339Nano))
	default:
		return fmt.Errorf("%s of %#x: a value of type %T", f, uid, v)
	}
	return nil
}

// value writes one value. The predicate may end with a language.
func (e *exporter) value(uid int64, pred, kind, text string) {
	if e.json {
		e.object(uid, pred)
		if kind == "int" || kind == "float" {
			_, _ = e.out.WriteString(text)
		} else {
			e.text(text)
		}
		_ = e.out.WriteByte('}')
		return
	}
	pred, lang, translated := strings.Cut(pred, "@")
	_, _ = fmt.Fprintf(e.out, "<%#x> <%s> ", uid, pred)
	e.text(text)
	switch {
	case translated:
		_, _ = e.out.WriteString("@" + lang)
	case kind == "geojson":
		_, _ = e.out.WriteString("^^<geo:geojson>")
	default:
		_, _ = e.out.WriteString("^^<xs:" + kind + ">")
	}
	_, _ = e.out.WriteString(" <0x0> .\n")
	e.triples++
}

// object starts the object of one triple.
func (e *exporter) object(uid int64, pred string) {
	if e.triples > 0 {
		_, _ = e.out.WriteString(",\n")
	}
	e.triples++
	_, _ = fmt.Fprintf(e.out, `  {"uid":"%#x","namespace":"0x0",%q:`, uid, pred)
}

func (e *exporter) text(s string) {
	b, _ := json.Marshal(s) // a string always has a JSON form
	_, _ = e.out.Write(b)
}

// pairs writes a relation, in the direction of f: its inverse, if any, writes the other one.
func (e *exporter) pairs(ctx context.Context, tx pgx.Tx, f *model.Field, sql string) error {
	rows, err := tx.Query(ctx, sql)
	if err != nil {
		return err
	}
	var src, dst int64
	_, err = pgx.ForEachRow(rows, []any{&src, &dst}, func() error {
		if e.linked != nil {
			e.linked[src], e.linked[dst] = true, true
		}
		if e.json {
			e.object(src, f.Predicate)
			_, _ = fmt.Fprintf(e.out, `[{"uid":"%#x"}]}`, dst)
			return nil
		}
		_, _ = fmt.Fprintf(e.out, "<%#x> <%s> <%#x> <0x0> .\n", src, f.Predicate, dst)
		e.triples++
		return nil
	})
	return err
}
