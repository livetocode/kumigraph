package server

import (
	"bytes"
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/livetocode/kumigraph/internal/testdb"
)

// refresh imports what prod has into a new database, with the nodes that were made in dev.
func refresh(t *testing.T, prod, dev *Server, text string) (*Server, map[string]int, int) {
	t.Helper()
	ctx := context.Background()
	r := rules(t, text)
	r.Secret = "a key of thirty-two characters!!"
	plan, err := r.Plan(prod.Store.Model)
	if err != nil {
		t.Fatal(err)
	}
	var rdf bytes.Buffer
	if _, err := prod.Store.Export(ctx, &rdf, "rdf", plan); err != nil {
		t.Fatal(err)
	}
	s, err := New(workshop)
	if err != nil {
		t.Fatal(err)
	}
	s.Store.Pool = testdb.Open(t)
	if err := s.Store.CreateTables(ctx); err != nil {
		t.Fatal(err)
	}
	report, err := s.Store.Load(ctx, &rdf, dev.Store)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Store.CreateIndexes(ctx); err != nil {
		t.Fatal(err)
	}
	return s, report.Notes, report.Kept
}

const workshop = `
interface Thing { id: ID! code: String! @id(interface: true) }
type Tool implements Thing { price: Int tags: [String] made: DateTime at: Point pin: String title: String @dgraph(pred: "Tool.title@fr")
  box: Box @hasInverse(field: tools) near: [Tool] @hasInverse(field: near) owner: User }
type Box implements Thing { tools: [Tool] }
type User { mail: String! @id tools: [Tool] log: [Log] }
type Log { id: ID! text: String }`

func TestKeepNew(t *testing.T) {
	prod, _, err := importWith(t, workshop, "")
	if err != nil {
		t.Fatal(err)
	}
	do := func(s *Server, q string) {
		t.Helper()
		if out := ask(s, q); strings.Contains(out, "errors") {
			t.Fatalf("%s\n%s", q, out)
		}
	}
	same := func(s *Server, q, want string) {
		t.Helper()
		if got := ask(s, q); got != `{"data":`+want+`}` {
			t.Errorf("%s\n got %s\nwant %s", q, got, want)
		}
	}
	const text = `
keep: {Tool: [code, tags, pin, title], Box: [code], Log: [text]}
replace: {User: [mail]}
drop: {Tool: [at]}`
	do(prod, `mutation { addBox(input: [{code: "b1"}, {code: "b2"}]) { numUids }
		addTool(input: [{code: "t1", price: 1, box: {code: "b1"}, owner: {mail: "ann@example.com", log: [{text: "in"}]}}, {code: "t2", price: 2}, {code: "gone"}]) { numUids } }`)

	empty, _, err := importWith(t, workshop, "")
	if err != nil {
		t.Fatal(err)
	}
	dev, _, kept := refresh(t, prod, empty, text)
	if kept != 0 {
		t.Fatalf("%d nodes kept from an empty database", kept)
	}
	var user struct{ QueryUser []struct{ Mail string } }
	answer(t, dev, `{ queryUser { mail } }`, &user)
	mail := user.QueryUser[0].Mail
	if !strings.HasPrefix(mail, "anon-") {
		t.Fatal(mail)
	}

	// in development: new nodes, with links in both directions, and changes of the nodes of production
	do(dev, `mutation { addTool(input: [
		{code: "d1", price: 7, tags: ["x", "y"], made: "2026-01-02T03:04:05Z", at: {longitude: 1.5, latitude: 2}, title: "Clé \"é\"", box: {code: "b1"}, near: [{code: "t2"}, {code: "gone"}], owner: {mail: "`+mail+`"}},
		{code: "d2", near: [{code: "d1"}], box: {code: "devbox"}}, {code: "both", price: 1}]) { numUids }
		updateTool(input: {filter: {code: {eq: "t2"}}, set: {price: 99, box: {code: "devbox"}}}) { numUids }
		updateTool(input: {filter: {code: {eq: "t1"}}, set: {box: {code: "devbox"}}}) { numUids } }`)
	do(dev, `mutation { updateUser(input: {filter: {mail: {eq: "`+mail+`"}}, set: {log: [{text: "dev"}]}}) { numUids } }`)
	// and meanwhile in production
	do(prod, `mutation { deleteTool(filter: {code: {eq: "gone"}}) { numUids } addTool(input: [{code: "t3"}, {code: "t4"}, {code: "t5"}, {code: "both", price: 2}]) { numUids } }`)

	const all = `{ queryTool(order: {asc: code}) { code price tags made title at { longitude latitude } box { code } near(order: {asc: code}) { code } owner { log(order: {asc: text}) { text } } } }`
	const want = `{"queryTool":[` +
		`{"code":"both","price":2,"tags":[],"made":null,"title":null,"at":null,"box":null,"near":[],"owner":null},` +
		`{"code":"d1","price":7,"tags":["x","y"],"made":"2026-01-02T03:04:05Z","title":"Clé \"é\"","at":{"longitude":1.5,"latitude":2},"box":{"code":"b1"},"near":[{"code":"d2"},{"code":"t2"}],"owner":{"log":[{"text":"dev"},{"text":"in"}]}},` +
		`{"code":"d2","price":null,"tags":[],"made":null,"title":null,"at":null,"box":{"code":"devbox"},"near":[{"code":"d1"}],"owner":null},` +
		`{"code":"t1","price":1,"tags":[],"made":null,"title":null,"at":null,"box":{"code":"b1"},"near":[],"owner":{"log":[{"text":"dev"},{"text":"in"}]}},` +
		`{"code":"t2","price":2,"tags":[],"made":null,"title":null,"at":null,"box":{"code":"devbox"},"near":[{"code":"d1"}],"owner":null},` +
		`{"code":"t3","price":null,"tags":[],"made":null,"title":null,"at":null,"box":null,"near":[],"owner":null},` +
		`{"code":"t4","price":null,"tags":[],"made":null,"title":null,"at":null,"box":null,"near":[],"owner":null},` +
		`{"code":"t5","price":null,"tags":[],"made":null,"title":null,"at":null,"box":null,"near":[],"owner":null}]}`
	dev, notes, kept := refresh(t, prod, dev, text)
	same(dev, all, want)
	if kept != 4 { // d1, d2, devbox, and the log
		t.Errorf("%d nodes kept", kept)
	}
	if want := map[string]int{
		"Tool: a node made in the old database is in the export too, which wins":     1,
		"Tool: a node that has a link with a kept one is not in the export any more": 1,
		"Tool.box: the inverse says something else, left out":                        1,
		"Box.tools: the inverse says something else, left out":                       1,
	}; !reflect.DeepEqual(notes, want) {
		t.Errorf("notes %v", notes)
	}

	// what was kept once is kept again, and a new node does not take the uid of another one
	do(dev, `mutation { addTool(input: [{code: "d3"}]) { numUids } deleteTool(filter: {code: {eq: "d3"}}) { numUids } }`)
	dev, _, kept = refresh(t, prod, dev, text)
	same(dev, all, want)
	if kept != 4 {
		t.Errorf("%d nodes kept the second time", kept)
	}
	do(dev, `mutation { addBox(input: [{code: "last"}]) { numUids } }`)
}

func TestKeepNewRefuses(t *testing.T) {
	s, _, err := importWith(t, workshop, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	old, err := New(workshop)
	if err != nil {
		t.Fatal(err)
	}
	old.Store.Pool = testdb.Open(t)
	if err := old.Store.CreateTables(ctx); err != nil { // as a server does, without an import
		t.Fatal(err)
	}
	if _, err := s.Store.Load(ctx, strings.NewReader(""), old.Store); err == nil || !strings.Contains(err.Error(), "not made by an import") {
		t.Error(err)
	}
}
