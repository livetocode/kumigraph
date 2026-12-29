package postgres

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"sync"

	"github.com/livetocode/kumigraph/internal/x"
	"github.com/livetocode/kumigraph/model"
	"github.com/livetocode/kumigraph/plan"
	"github.com/livetocode/kumigraph/schema"
)

// encoder turns the JSON of PostgreSQL into the one of GraphQL in a single pass, without decoding it: it
// puts the keys of the response, and applies the null rules (a missing list is [], a missing value of a
// non-null field removes its parent and gives an error).
type encoder struct {
	in   []byte
	pos  int
	out  []byte
	errs x.GqlErrorList
	path []any
}

func (e *encoder) space() {
	for e.pos < len(e.in) {
		switch e.in[e.pos] {
		case ' ', '\n', '\t', '\r':
			e.pos++
		default:
			return
		}
	}
}

func (e *encoder) peek() byte {
	e.space()
	if e.pos >= len(e.in) {
		return 0
	}
	return e.in[e.pos]
}

// next consumes c, which must be the next character.
func (e *encoder) next(c byte) {
	if e.peek() != c {
		panic(fmt.Sprintf("unexpected JSON from PostgreSQL at %d: want %q", e.pos, c))
	}
	e.pos++
}

// raw consumes a scalar or an array of scalars.
func (e *encoder) raw() []byte {
	e.space()
	start, depth := e.pos, 0
	for e.pos < len(e.in) {
		switch e.in[e.pos] {
		case '"':
			for e.pos++; e.in[e.pos] != '"'; e.pos++ {
				if e.in[e.pos] == '\\' {
					e.pos++
				}
			}
		case '[', '{':
			depth++
		case ']', '}':
			if depth == 0 {
				return e.in[start:e.pos]
			}
			depth--
		case ',':
			if depth == 0 {
				return e.in[start:e.pos]
			}
		}
		e.pos++
	}
	return e.in[start:e.pos]
}

func (e *encoder) nonNull(f *plan.Field) {
	p := append(append([]any{}, e.path...), f.Key)
	e.errs = append(e.errs, f.Source.GqlErrorf(p, schema.ErrExpectedNonNull, f.Source.Name(), f.Source.Type()))
}

// null writes the value of a missing field, or returns false if the parent has to go.
func (e *encoder) null(f *plan.Field) bool {
	if v := f.Source.NullValue(); v != nil {
		e.out = append(e.out, v...)
		return true
	}
	e.nonNull(f)
	return false
}

// list encodes the objects of a list. ok is false when an element that cannot be null is.
func (e *encoder) list(n *plan.Node, nullable bool) (ok bool) {
	ok = true
	e.next('[')
	e.out = append(e.out, '[')
	for i := 0; e.peek() != ']'; i++ {
		if i > 0 {
			e.next(',')
			e.out = append(e.out, ',')
		}
		e.path = append(e.path, i)
		start := len(e.out)
		if !e.object(n) {
			e.out = append(e.out[:start], "null"...)
			ok = ok && nullable
		}
		e.path = e.path[:len(e.path)-1]
	}
	e.next(']')
	e.out = append(e.out, ']')
	return ok
}

// separator goes to the value i of an array that builder.array wrote, and end leaves the array after n values.
func (e *encoder) separator(i int) {
	if i > 0 {
		e.next(',')
		if i%maxValues == 0 {
			e.next('[')
		}
	}
}

func (e *encoder) end(n int) {
	for range 1 + max(0, n-1)/maxValues {
		e.next(']')
	}
}

func (e *encoder) key(key string, first bool) {
	if !first {
		e.out = append(e.out, ',')
	}
	e.out = append(append(append(e.out, '"'), key...), '"', ':') // a name of GraphQL has nothing to escape
}

// object encodes one object, and returns false if it has to be null.
func (e *encoder) object(n *plan.Node) bool {
	var t *model.Type
	skip := 0
	if len(n.Type.Members) > 1 { // the name of the type comes first
		skip = 1
		e.next('[')
		t = typeNamed(n.Type, string(bytes.Trim(e.raw(), `"`)))
	} else if t = n.Type; len(t.Members) == 1 {
		t = t.Members[0]
	}
	total := skip
	for _, f := range n.Fields {
		if !f.Typename && f.For(t) {
			total++
		}
	}
	ok, first, i := true, true, skip
	if skip == 0 {
		e.next('[')
	}
	e.out = append(e.out, '{')
	for _, f := range n.Fields {
		if !f.For(t) {
			continue
		}
		e.key(f.Key, first)
		first = false
		if f.Typename {
			e.out = strconv.AppendQuote(e.out, t.Name)
			continue
		}
		e.separator(i)
		i++
		// the input is always read to the end of the object, even once the result is known
		ok = e.value(f) && ok
	}
	e.end(total)
	e.out = append(e.out, '}')
	return ok
}

// aggregate encodes an object of computed values. All of them may be null.
func (e *encoder) aggregate(n *plan.Node) {
	e.next('[')
	e.out = append(e.out, '{')
	total := 0
	for i, a := range n.Aggregate {
		e.key(a.Key, i == 0)
		if a.Func == "" {
			e.out = strconv.AppendQuote(e.out, a.Type)
			continue
		}
		e.separator(total)
		total++
		e.out = append(e.out, scalar(a.Def, e.raw())...)
	}
	e.end(total)
	e.out = append(e.out, '}')
}

// scalar gives a value its form in GraphQL.
func scalar(f *model.Field, v []byte) []byte {
	if f != nil && f.Scalar == "DateTime" {
		return bytes.ReplaceAll(v, []byte(`+00:00"`), []byte(`Z"`))
	}
	return v
}

func (e *encoder) value(f *plan.Field) bool {
	if e.peek() == 'n' {
		e.pos += len("null")
		return e.null(f)
	}
	if f.Child == nil && f.Def.Geo != "" {
		var v any
		d := json.NewDecoder(bytes.NewReader(e.raw()))
		d.UseNumber()
		if err := d.Decode(&v); err != nil {
			panic(err)
		}
		e.out = geoObject(e.out, f.Def.Geo, v, f.Source)
		return true
	}
	if f.Child == nil {
		e.out = append(e.out, scalar(f.Def, e.raw())...)
		return true
	}
	if f.Child.Aggregate != nil {
		e.aggregate(f.Child)
		return true
	}
	e.path = append(e.path, f.Key)
	defer func() { e.path = e.path[:len(e.path)-1] }()
	typ := f.Source.Type()
	start := len(e.out)
	if typ.ListType() != nil {
		if e.list(f.Child, typ.ListType().Nullable()) {
			return true
		}
	} else if e.object(f.Child) {
		return true
	}
	e.out = append(e.out[:start], "null"...)
	return typ.Nullable()
}

func typeNamed(t *model.Type, name string) *model.Type {
	for _, m := range t.Members {
		if m.Name == name {
			return m
		}
	}
	return t
}

// encodeRows returns the value of a root field: a list, or for get the first object. next gives the objects one at a
// time, and nil at the end. grown hears about the size of the answer, and may refuse it.
func encodeRows(f schema.Field, n *plan.Node, next func() ([]byte, error), grown func(int) error) (_ []byte, _ x.GqlErrorList, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%s: %v", f.Name(), r)
		}
	}()
	e, typ, ok := &encoder{path: []any{f.ResponseName()}, out: buffers.Get().([]byte)[:0]}, f.Type(), true
	if typ.ListType() == nil {
		in, err := next()
		if err != nil {
			return nil, nil, err
		}
		if in == nil {
			e.path = nil
			if !e.null(&plan.Field{Key: f.ResponseName(), Source: f}) {
				return nil, e.errs, nil
			}
			return e.out, e.errs, nil
		}
		e.in = in
		ok = e.object(n)
		if err := grown(len(e.out)); err != nil {
			return nil, nil, err
		}
	} else {
		nullable, counted := typ.ListType().Nullable(), 0
		e.out = append(e.out, '[')
		for i := 0; ; i++ {
			in, err := next()
			if err != nil {
				return nil, nil, err
			}
			if in == nil {
				break
			}
			if i > 0 {
				e.out = append(e.out, ',')
			}
			e.in, e.pos, e.path = in, 0, append(e.path[:1], i)
			start := len(e.out)
			if !e.object(n) {
				e.out = append(e.out[:start], "null"...)
				ok = ok && nullable
			}
			if err := grown(len(e.out) - counted); err != nil {
				return nil, nil, err
			}
			counted = len(e.out)
		}
		e.out = append(e.out, ']')
	}
	if !ok {
		if !typ.Nullable() {
			return nil, e.errs, nil
		}
		e.out = []byte("null")
	}
	return e.out, e.errs, nil
}

// encode returns the value of a root field that is one value: an aggregate.
func encode(f schema.Field, n *plan.Node, in []byte) (_ []byte, _ x.GqlErrorList, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%s: %v", f.Name(), r)
		}
	}()
	root := &plan.Field{Key: f.ResponseName(), Def: &model.Field{}, Child: n, Source: f}
	e := &encoder{in: in, out: make([]byte, 0, len(in))}
	computed := n.Aggregate == nil
	for _, a := range n.Aggregate {
		computed = computed || a.Func != ""
	}
	if !computed { // aggregateX { __typename } is null in Dgraph, at the root only
		return []byte("null"), nil, nil
	}
	if len(in) == 0 {
		in = []byte("null")
		e.in = in
	}
	if !e.value(root) {
		return nil, e.errs, nil
	}
	return e.out, e.errs, nil
}

// buffers keep the room of the answers that are sent: an answer that grows from nothing is copied many times.
var buffers = sync.Pool{New: func() any { return []byte(nil) }}

const (
	minKept = 4 << 10
	maxKept = 4 << 20 // a rare huge answer does not stay in memory
)

// Release takes back the text of an answer, that the caller must not use any more.
func Release(b []byte) {
	if cap(b) >= minKept && cap(b) <= maxKept {
		buffers.Put(b) //nolint:staticcheck // the slice header that this allocates is nothing next to the text
	}
}
