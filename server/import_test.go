package server

import (
	"bytes"
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/livetocode/kumigraph/internal/testdb"
	"github.com/livetocode/kumigraph/schema"
)

const stock = `
interface Item { id: ID! code: String! @id }
type Tool implements Item { price: Float @search tags: [String] @search(by: [exact]) text: String @search(by: [term, fulltext, regexp]) made: DateTime
  box: Box @hasInverse(field: tools) near: [Tool] @hasInverse(field: near) twin: Tool @hasInverse(field: twinOf) twinOf: Tool
  vector: [Float!] @embedding at: Point zone: Polygon big: Int64 ok: Boolean
  title: String @dgraph(pred: "Tool.title@.") titleFr: String @dgraph(pred: "Tool.title@fr") }
type Box implements Item { tools: [Tool] labels: [Label] @hasInverse(field: boxes) }
type Label { name: String! @id boxes: [Box] }`

// What dgraph export writes, and what years of use leave in a database.
const export = `<0x1> <dgraph.type> "Box" <0x0> .
<0x1> <dgraph.type> "Item" <0x0> .
<0x1> <Item.code> "b1" <0x0> .
<0x2> <dgraph.type> "Box" <0x0> .
<0x2> <Item.code> "b2" <0x0> .
<0x3> <dgraph.type> "Label" <0x0> .
<0x3> <Label.name> "red \"é\" \u000a line" <0x0> .
<0x1> <Box.labels> <0x3> <0x0> .
<0x3> <Label.boxes> <0x1> <0x0> .
<0x3> <Label.boxes> <0x2> <0x0> .
<0x10> <dgraph.type> "Tool" <0x0> .
<0x10> <Item.code> "t1" <0x0> .
<0x10> <Tool.price> "2.5"^^<xs:float> <0x0> .
<0x10> <Tool.tags> "x" <0x0> .
<0x10> <Tool.tags> "y" <0x0> .
<0x10> <Tool.text> "a zero \u0000 here" <0x0> .
<0x10> <Tool.made> "2026-01-02T03:04:05.123456789Z"^^<xs:dateTime> <0x0> .
<0x10> <Tool.box> <0x1> <0x0> (since=2020) .
<0x1> <Box.tools> <0x10> <0x0> .
<0x10> <Tool.near> <0x11> <0x0> .
<0x10> <Tool.near> <0x99> <0x0> .
<0x10> <Tool.box> <0x3> <0x0> .
<0x10> <Tool.twin> <0x11> <0x0> .
<0x12> <Tool.twin> <0x11> <0x0> .
<0x11> <Tool.twinOf> <0x12> <0x0> .
<0x10> <Tool.vector> "[0.5, -1, 2]"^^<xs:float32vector> <0x0> .
<0x10> <Tool.at> "{'type':'Point','coordinates':[-73.5,45.5]}"^^<geo:geojson> <0x0> .
<0x10> <Tool.zone> "{'type':'Polygon','coordinates':[[[1,2],[3,4],[5,1],[1,2]]]}"^^<geo:geojson> <0x0> .
<0x10> <Tool.big> "9007199254740993"^^<xs:int> <0x0> .
<0x10> <Tool.ok> "false"^^<xs:boolean> <0x0> .
<0x10> <Tool.title> "Marteau"@fr <0x0> .
<0x10> <Tool.old> "gone" <0x0> .
<0x11> <dgraph.type> "Tool" <0x0> .
<0x11> <Item.code> "t2" <0x0> .
<0x12> <dgraph.type> "Tool" <0x0> .
<0x12> <Item.code> "t3" <0x0> .
<0x20> <dgraph.type> "Forgotten" <0x0> .
<0x21> <Item.code> "nobody" <0x0> .
`

func importInto(t *testing.T, rdf string) (*Server, map[string]int, error) {
	t.Helper()
	return importWith(t, stock, rdf)
}

func importWith(t *testing.T, input, rdf string) (*Server, map[string]int, error) {
	t.Helper()
	s, err := New(input)
	if err != nil {
		t.Fatal(err)
	}
	s.Store.Pool = testdb.Open(t)
	ctx := context.Background()
	if err := s.Store.CreateTables(ctx); err != nil {
		t.Fatal(err)
	}
	r, err := s.Store.Load(ctx, strings.NewReader(rdf), nil)
	if err != nil {
		return s, nil, err
	}
	return s, r.Notes, s.Store.CreateIndexes(ctx)
}

func ask(s *Server, q string) string {
	var out bytes.Buffer
	_, _ = s.Do(context.Background(), &schema.Request{Query: q}).WriteTo(&out)
	return out.String()
}

func TestImport(t *testing.T) {
	s, notes, err := importInto(t, export)
	if err != nil {
		t.Fatal(err)
	}
	for q, want := range map[string]string{
		`{ getTool(code: "t1") { id code price tags text made big ok titleFr title vector at { longitude latitude } zone { coordinates { points { longitude latitude } } } } }`: `{"data":{"getTool":{"id":"0x10","code":"t1","price":2.5,"tags":["x","y"],"text":"a zero  here","made":"2026-01-02T03:04:05.123456Z",` +
			`"big":9007199254740993,"ok":false,"titleFr":"Marteau","title":"Marteau","vector":[0.5,-1,2],"at":{"longitude":-73.5,"latitude":45.5},` +
			`"zone":{"coordinates":[{"points":[{"longitude":1,"latitude":2},{"longitude":3,"latitude":4},{"longitude":5,"latitude":1},{"longitude":1,"latitude":2}]}]}}}}`,
		`{ queryTool(order: {asc: code}) { code box { code } near { code } twin { code } twinOf { code } } }`: `{"data":{"queryTool":[{"code":"t1","box":{"code":"b1"},"near":[{"code":"t2"}],"twin":null,"twinOf":null},` +
			`{"code":"t2","box":null,"near":[{"code":"t1"}],"twin":null,"twinOf":{"code":"t3"}},{"code":"t3","box":null,"near":[],"twin":{"code":"t2"},"twinOf":null}]}}`,
		`{ queryLabel { name boxes { code } } queryBox(filter: {code: {eq: "b2"}}) { labels { name } tools { code } } }`: `{"data":{"queryLabel":[{"name":"red \"é\" \n line","boxes":[{"code":"b1"},{"code":"b2"}]}],` +
			`"queryBox":[{"labels":[{"name":"red \"é\" \n line"}],"tools":[]}]}}`,
		// the next id is not one that the import used
		`mutation { addBox(input: [{code: "b3"}]) { box { id } } }`:    `{"data":{"addBox":{"box":[{"id":"0x22"}]}}}`,
		`{ queryTool(filter: {text: {anyofterms: "ZERO"}}) { code } }`: `{"data":{"queryTool":[{"code":"t1"}]}}`,
	} {
		if got := ask(s, q); got != want {
			t.Errorf("%s\n got %s\nwant %s", q, got, want)
		}
	}
	// everything that is left out is said
	want := map[string]int{
		"type Forgotten is not in the schema":                              1,
		"Item.code on a node without a type":                               1,
		"Tool.old on a Tool, that does not have this field":                1,
		"Tool.near to a node that does not exist anymore":                  1,
		"Tool.box to a Label":                                              1,
		"facets of Tool.box":                                               1,
		"Tool.text: a character U+0000 was removed, PostgreSQL refuses it": 1,
		"Tool.near without its inverse Tool.near":                          1,
		"Label.boxes without its inverse Box.labels":                       1,
		"Tool.twin without its inverse Tool.twinOf":                        1,
		"Tool.twin: the target already has another source, left out":       1,
	}
	if !reflect.DeepEqual(notes, want) {
		t.Errorf("notes %v\n want %v", notes, want)
	}
}

func TestImportRefuses(t *testing.T) {
	node := `<0x1> <dgraph.type> "Tool" <0x0> .` + "\n" + `<0x1> <Item.code> "t1" <0x0> .` + "\n"
	for name, tc := range map[string]struct{ rdf, want string }{
		"cut at the end": {node + `<0x1> <Tool.text> "abc" <0x`, "cannot read"},
		"no object":      {node + "<0x1> <Tool.text> ", "cannot read"},
		"cut in a text":  {node + `<0x1> <Tool.text> "abc`, "cannot read"},
		"cut in a node":  {node + `<0x1> <Tool.box> <0x`, "cannot read"},
		"bad uid":        {node + `<_:x> <Tool.text> "a" <0x0> .`, "cannot read"},
		"not a number":   {node + `<0x1> <Tool.price> "cheap" <0x0> .`, "Tool.price of 0x1"},
		"two types":      {node + `<0x1> <dgraph.type> "Box" <0x0> .`, "two types"},
		"same id twice":  {node + `<0x2> <dgraph.type> "Tool" <0x0> .` + "\n" + `<0x2> <Item.code> "t1" <0x0> .`, "could not create unique index"},
	} {
		if _, _, err := importInto(t, tc.rdf); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
