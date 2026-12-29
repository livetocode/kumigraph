package server

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/livetocode/kumigraph/plan"
	"github.com/livetocode/kumigraph/schema"
)

// sqlOf returns the SQL of the first query of q.
func sqlOf(t *testing.T, s *Server, q string) string {
	t.Helper()
	op, err := s.Schema.Operation(&schema.Request{Query: q})
	if err != nil {
		t.Fatal(err)
	}
	n, err := plan.Build(plan.NewAccess(s.Store.Model, nil, nil), op.Queries()[0])
	if err != nil {
		t.Fatal(err)
	}
	sql, _, err := s.Store.Query(n)
	if err != nil {
		t.Fatal(err)
	}
	return sql
}

// The pages of a list in descending order are the ones of the whole list, wherever they stop among the missing values and the equal ones.
func TestPagesInDescendingOrder(t *testing.T) {
	s := open(t, `type Note { code: String! @id  rank: Int @search  at: DateTime @search  plain: Int  name: String @search(by: [exact])  owner: Owner @hasInverse(field: notes) }
type Owner { name: String! @id  notes: [Note] }`)
	var in []string
	for i := range 40 {
		n := fmt.Sprintf(`{code: "c%02d", plain: %d, owner: {name: "o%d"}`, i, i%4, i%2)
		if i%3 != 0 {
			n += fmt.Sprintf(`, rank: %d`, i%5)
		}
		if i%7 == 0 {
			n += fmt.Sprintf(`, name: "n%d"`, i%2)
		}
		in = append(in, n+"}")
	}
	must(t, s, `mutation { addNote(input: [`+strings.Join(in, ",")+`]) { numUids } }`)
	list := func(args string) (codes []string) {
		var out struct {
			Data struct{ QueryNote []struct{ Code string } }
		}
		if err := json.Unmarshal([]byte(must(t, s, `{ queryNote(`+args+`) { code } }`)), &out); err != nil {
			t.Fatal(err)
		}
		for _, n := range out.Data.QueryNote {
			codes = append(codes, n.Code)
		}
		return codes
	}
	for _, order := range []string{`{desc: rank}`, `{desc: rank, then: {asc: name}}`, `{desc: name, then: {desc: rank, then: {asc: plain}}}`, `{desc: at}`, `{desc: code}`} {
		if sql := sqlOf(t, s, `{ queryNote(order: `+order+`, first: 3) { code } }`); !strings.Contains(sql, "UNION ALL") {
			t.Errorf("%s reads the whole table: %s", order, sql)
		}
		for _, filter := range []string{``, `, filter: {rank: {ge: 2}}`, `, filter: {not: {has: rank}}`, `, filter: {name: {eq: "none"}}`} {
			all := list(`order: ` + order + filter)
			for _, first := range []int{1, 7, 26, 27, 100} {
				for _, offset := range []int{0, 1, 13, 26, 39, 40} {
					want := all[min(offset, len(all)):min(offset+first, len(all))]
					if got := list(fmt.Sprintf(`order: %s, first: %d, offset: %d%s`, order, first, offset, filter)); !slices.Equal(got, want) {
						t.Fatalf("%s first %d offset %d%s:\n got %v\nwant %v", order, first, offset, filter, got, want)
					}
				}
			}
		}
	}
	// with a relation and @cascade in the page
	got := must(t, s, `{ queryNote(order: {desc: rank}, first: 2, filter: {rank: {le: 3}}) @cascade { code rank owner(filter: {name: {eq: "o1"}}) { name } } }`)
	if want := `{"data":{"queryNote":[{"code":"c13","rank":3,"owner":{"name":"o1"}},{"code":"c23","rank":3,"owner":{"name":"o1"}}]}}`; got != want {
		t.Error(got)
	}
	// the end of the numbers
	if got := list(`order: {desc: rank}, first: 2, offset: 2147483647`); len(got) != 0 {
		t.Error(got)
	}
	for _, args := range []string{`order: {desc: plain}, first: 3`, `order: {asc: rank}, first: 3`, `order: {desc: rank}`, `first: -3`} {
		if sql := sqlOf(t, s, `{ queryNote(`+args+`) { code } }`); strings.Contains(sql, "UNION ALL") {
			t.Errorf("%s: %s", args, sql)
		}
	}
}

// Several aggregates of one relation have the same values together and apart.
func TestAggregatesOfOneRelation(t *testing.T) {
	s := open(t, `type Disk { code: String! @id  size: Int @search  price: Float  bound: Boolean @search  tags: [String] @search  claim: Claim  name: String @search(by: [exact, regexp]) }
type Claim { code: String! @id }
type Class { code: String! @id  disks: [Disk]  others: [Disk] }`)
	var disks []string
	for i := range 12 {
		d := fmt.Sprintf(`{code: "d%d", size: %d, price: %d.5, name: "n%d"`, i, i*10, i, i%3)
		if i%2 == 0 {
			d += fmt.Sprintf(`, bound: %v`, i%4 == 0)
		}
		if i%3 == 0 {
			d += fmt.Sprintf(`, claim: {code: "c%d"}, tags: ["x"]`, i)
		}
		disks = append(disks, d+"}")
	}
	must(t, s, `mutation { addClass(input: [{code: "full", disks: [`+strings.Join(disks, ",")+`], others: [{code: "d1"}]}, {code: "empty"}]) { numUids } }`)
	fields := []string{
		`disksAggregate { count sizeSum }`,
		`disksAggregate(filter: {}) { __typename count }`,
		`disksAggregate(filter: {bound: true}) { count sizeMin sizeMax priceAvg nameMin }`,
		`disksAggregate(filter: {not: {bound: true}}) { sizeSum priceSum }`,
		`disksAggregate(filter: {has: claim}) { count }`,
		`disksAggregate(filter: {and: [{has: claim}, {or: [{size: {gt: 50}}, {name: {eq: "n0"}}]}]}) { count priceMax }`,
		`disksAggregate(filter: {size: {gt: 1000}}) { count sizeAvg }`,
		`disksAggregate(filter: {name: {regexp: "/n1/"}}) { count }`,
		`othersAggregate { count }`,
		`othersAggregate(filter: {size: {lt: 5}}) { count sizeMax }`,
	}
	value := func(q string) map[string]map[string]json.RawMessage {
		var out struct {
			Data struct {
				QueryClass []map[string]json.RawMessage
			}
		}
		if err := json.Unmarshal([]byte(must(t, s, `{ queryClass { code `+q+` } }`)), &out); err != nil {
			t.Fatal(err)
		}
		classes := map[string]map[string]json.RawMessage{}
		for _, c := range out.Data.QueryClass {
			classes[string(c["code"])] = c
		}
		return classes
	}
	all := ""
	for i, f := range fields {
		all += fmt.Sprintf(" a%d: %s", i, f)
	}
	together := value(all)
	for i, f := range fields {
		for class, v := range value("a: " + f) {
			if got := together[class][fmt.Sprintf("a%d", i)]; string(got) != string(v["a"]) {
				t.Errorf("%s %s: %s together, %s alone", class, f, got, v["a"])
			}
		}
	}
	if got := string(together[`"full"`]["a2"]); got != `{"count":3,"sizeMin":0,"sizeMax":80,"priceAvg":4.5,"nameMin":"n0"}` {
		t.Error(got)
	}
	// the relation is read once for the first seven, once for the text that has an index of its own, and once for the others
	if n := strings.Count(sqlOf(t, s, `{ queryClass { code`+all+` } }`), `FROM "Disk"`); n != 3 {
		t.Errorf("Disk is read %d times", n)
	}
	// without one that reads everything, each one keeps its index
	if n := strings.Count(sqlOf(t, s, `{ queryClass { a: `+fields[2]+` b: `+fields[4]+` } }`), `FROM "Disk"`); n != 2 {
		t.Errorf("Disk is read %d times", n)
	}
}

// The reads of one request that run at once give the answer of the ones that run in order, and leave connections for others.
func TestReadsAtOnce(t *testing.T) {
	s := open(t, `type A { n: Int! @search  text: String }`)
	s.Wait()
	for i := range 20 {
		must(t, s, fmt.Sprintf(`mutation { addA(input: [{n: %d, text: "%s"}]) { numUids } }`, i, strings.Repeat(fmt.Sprint(i%10), 3000)))
	}
	q, want := "{", `{"data":{`
	for i := range 20 {
		q += fmt.Sprintf(` q%d: queryA(filter: {n: {eq: %d}}) { n text } c%d: aggregateA(filter: {n: {lt: %d}}) { count }`, i, i, i, i)
		want += fmt.Sprintf(`"q%d":[{"n":%d,"text":"%s"}],"c%d":{"count":%d},`, i, i, strings.Repeat(fmt.Sprint(i%10), 3000), i, i)
	}
	q, want = q+"}", strings.TrimSuffix(want, ",")+"}}"
	var all sync.WaitGroup
	for range 6 {
		all.Go(func() {
			for range 10 {
				if got := ask(s, q); got != want {
					t.Errorf("%.300s", got)
					return
				}
			}
		})
	}
	all.Wait()

	if s.Store.Pool.Config().MaxConns < 4 {
		t.Skip("too few connections")
	}
	if s.Store.Idle(3) == 0 {
		t.Error("nothing at once on a server that does nothing")
	}
	for range s.Store.Pool.Config().MaxConns / 2 {
		c, err := s.Store.Pool.Acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Release()
	}
	if n := s.Store.Idle(3); n != 0 {
		t.Errorf("%d more connections while others work", n)
	}
	// a failure in one of them stays in its field, and a bug does not stop the server
	s.Store.Limits.Answer = 2000
	ctx, done := s.Store.Track(t.Context())
	defer done()
	resp := s.Do(ctx, &schema.Request{Query: `{ a: queryA(filter: {n: {eq: 1}}) { text } b: aggregateA { count } }`})
	if got := resp.Data.String(); got != `{"a":[],"b":{"count":20}}` || len(resp.Errors) != 1 {
		t.Error(got, resp.Errors)
	}
	defer func() {
		if p := recover(); p == nil || !strings.Contains(fmt.Sprint(p), "a bug") {
			t.Error(p)
		}
	}()
	s.atOnce([]func(){func() {}, func() { panic("a bug") }, func() {}})
}
