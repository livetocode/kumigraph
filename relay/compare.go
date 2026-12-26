package relay

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"
)

// answer is what a GraphQL server says.
type answer struct {
	Data   map[string]any `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

func parse(raw []byte) (*answer, error) {
	a := &answer{}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := d.Decode(a); err != nil {
		return nil, err
	}
	if a.Data == nil && a.Errors == nil {
		return nil, fmt.Errorf("not an answer of GraphQL: %.200s", raw)
	}
	return a, nil
}

func (a *answer) failed() bool { return len(a.Errors) > 0 }

func (a *answer) message() string {
	var l []string
	for _, e := range a.Errors {
		l = append(l, e.Message)
	}
	return strings.Join(l, "; ")
}

// written tells whether a mutation did something: a field that failed is null.
func (a *answer) written() bool {
	for _, v := range a.Data {
		if v != nil {
			return true
		}
	}
	return false
}

// oneError begins the difference between an answer and an error.
const oneError = "only one has an error"

// compare returns "same", "order" when only the order of the lists differs, or "different" and where.
func compare(a, b *answer) (kind, where string) {
	if a.failed() != b.failed() {
		return "different", fmt.Sprintf(oneError+": %q and %q", a.message(), b.message())
	}
	where = difference("", a.Data, b.Data)
	if where == "" {
		return "same", ""
	}
	if difference("", sorted(a.Data), sorted(b.Data)) == "" {
		return "order", where
	}
	return "different", where
}

// difference returns the first place where two answers differ, and both values, or nothing.
func difference(path string, a, b any) string {
	switch x := a.(type) {
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok {
			break
		}
		for _, k := range slices.Sorted(maps.Keys(x)) {
			if d := difference(path+"."+k, x[k], y[k]); d != "" {
				return d
			}
		}
		for _, k := range slices.Sorted(maps.Keys(y)) {
			if _, ok := x[k]; !ok {
				return fmt.Sprintf("%s.%s is only in the second one", path, k)
			}
		}
		return ""
	case []any:
		y, ok := b.([]any)
		if !ok {
			break
		}
		if len(x) != len(y) {
			return fmt.Sprintf("%s has %d and %d elements", path, len(x), len(y))
		}
		for i := range x {
			if d := difference(fmt.Sprintf("%s[%d]", path, i), x[i], y[i]); d != "" {
				return d
			}
		}
		return ""
	}
	if reflect.DeepEqual(a, b) || sameScalar(a, b) {
		return ""
	}
	return fmt.Sprintf("%s is %.100v and %.100v", path, a, b)
}

func sameScalar(a, b any) bool {
	if x, ok := a.(json.Number); ok {
		y, ok := b.(json.Number)
		if !ok {
			return false
		}
		if _, err := x.Int64(); err == nil {
			if _, err := y.Int64(); err == nil {
				return x == y // a float would not hold the large ones
			}
		}
		f, err := x.Float64()
		g, err2 := y.Float64()
		return err == nil && err2 == nil && f == g
	}
	x, ok := a.(string)
	y, ok2 := b.(string)
	if !ok || !ok2 || len(x) < 20 || len(y) < 20 { // PostgreSQL keeps the microseconds
		return false
	}
	s, err := time.Parse(time.RFC3339Nano, x)
	u, err2 := time.Parse(time.RFC3339Nano, y)
	return err == nil && err2 == nil && s.Truncate(time.Microsecond).Equal(u.Truncate(time.Microsecond))
}

// sorted returns a copy of v where the lists are in the order of their text.
func sorted(v any) any {
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, e := range v {
			out[k] = sorted(e)
		}
		return out
	case []any:
		type item struct {
			text string
			v    any
		}
		items := make([]item, len(v))
		for i, e := range v {
			e = sorted(e)
			b, _ := json.Marshal(e) // it was read from JSON
			items[i] = item{string(b), e}
		}
		slices.SortFunc(items, func(a, b item) int { return strings.Compare(a.text, b.text) })
		out := make([]any, len(v))
		for i := range items {
			out[i] = items[i].v
		}
		return out
	}
	return v
}
