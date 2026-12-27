package server

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/livetocode/kumigraph/schema"
)

// The examples of the documentation work: each block marked run is sent, in order, on the schema of the page.
func TestDocumentation(t *testing.T) {
	text, err := os.ReadFile("../docs/GRAPHQL.md")
	if err != nil {
		t.Fatal(err)
	}
	var s *Server
	n := 0
	for _, b := range regexp.MustCompile("(?s)```graphql (schema|run)\n(.*?)```").FindAllStringSubmatch(string(text), -1) {
		if b[1] == "schema" {
			s = admin(t, b[2]).Server
			continue
		}
		n++
		if invalid, refused := s.Check(&schema.Request{Query: b[2]}); invalid != nil || refused != nil {
			t.Errorf("Check refuses what works: %v %v\n%s", invalid, refused, b[2])
		}
		answer := must(t, s, b[2])
		t.Log(b[2], answer)
		if strings.Contains(answer, "[]") || strings.Contains(answer, `{"get`) && strings.Contains(answer, ":null}") {
			t.Errorf("an example that finds nothing:\n%s\n%s", b[2], answer)
		}
	}
	if n < 10 {
		t.Errorf("%d examples", n)
	}
	for _, m := range regexp.MustCompile("(?s)```graphql\n(type .*?)```").FindAllStringSubmatch(string(text), -1) {
		if _, err := New(strings.ReplaceAll(m[1], `"VerificationKey":"...","Header":"X-Auth-Token","Namespace":"https://example.com/claims","Algo":"RS256"`,
			`"VerificationKey":"secret","Header":"X-Auth-Token","Namespace":"https://example.com/claims","Algo":"HS256"`)); err != nil {
			t.Error(err)
		}
	}
}
