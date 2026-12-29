package server

import "testing"

// The cases of "What Dgraph gets wrong" in docs/COMPATIBILITY.md, that a Dgraph v25.5.1 fails. The two operators on one
// field are in filter_test.go.
func TestWhereDgraphIsWrong(t *testing.T) {
	const (
		book  = `type Book { sku: String! @id title: String }`
		teams = `interface Item { id: String! @id name: String }
			type Team implements Item { projects: [Project] @hasInverse(field: team) } type Project implements Item { team: Team }`
		page = `type Page { id: String! @id title: String next: Page }`
		cars = `type Car { id: String! @id owner: Owner } type Owner { id: String! @id name: String! }`
	)
	for _, tc := range []struct {
		name, input, data string
		steps             []string
	}{
		{"an interface finds the nodes that are older than itself", book, `mutation { addBook(input: [{sku: "a", title: "A"}, {sku: "b"}]) { numUids } }`, []string{
			`interface Product { price: Float } type Book implements Product { sku: String! @id title: String }`,
			`mutation { addBook(input: [{sku: "c", price: 1}]) { numUids } } => {"data":{"addBook":{"numUids":1}}}`,
			`{ aggregateProduct { count } queryProduct { price ... on Book { sku title } } } => {"data":{"aggregateProduct":{"count":3},"queryProduct":[{"price":null,"sku":"a","title":"A"},{"price":null,"sku":"b","title":null},{"price":1,"sku":"c","title":null}]}}`,
			`mutation { updateProduct(input: {filter: {}, set: {price: 2}}) { numUids } } => {"data":{"updateProduct":{"numUids":3}}}`}},
		{"two types with the same id", teams, `mutation { addTeam(input: [{id: "atlas", name: "the team"}]) { numUids } }`, []string{
			`mutation { addProject(input: [{id: "atlas", name: "the project", team: {id: "atlas"}}]) { numUids } } => {"data":{"addProject":{"numUids":1}}}`,
			`{ queryProject { name team { name } } queryTeam { name projects { name } } } => {"data":{"queryProject":[{"name":"the project","team":{"name":"the team"}}],"queryTeam":[{"name":"the team","projects":[{"name":"the project"}]}]}}`}},
		{"an upsert links to a node that comes later in it", page, `mutation { addPage(input: [{id: "z"}]) { numUids } }`, []string{
			`mutation { addPage(input: [{id: "a", title: "A", next: {id: "b"}}, {id: "b", title: "B"}], upsert: true) { numUids } } => {"data":{"addPage":{"numUids":2}}}`,
			`{ getPage(id: "a") { title next { id title } } } => {"data":{"getPage":{"title":"A","next":{"id":"b","title":"B"}}}}`}},
		{"no link to a deleted node", cars, `mutation { addCar(input: [{id: "c", owner: {id: "o", name: "Ann"}}]) { numUids } }`, []string{
			`mutation { deleteOwner(filter: {}) { numUids } } => {"data":{"deleteOwner":{"numUids":1}}}`,
			`{ queryCar { id owner { name } } has: queryCar(filter: {has: owner}) { id } } => {"data":{"queryCar":[{"id":"c","owner":null}],"has":[]}}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			changeSchema(t, tc.input, tc.data, tc.steps)
		})
	}
}
