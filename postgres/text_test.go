package postgres

import (
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestWords(t *testing.T) {
	long := strings.Repeat("abcdefghij", 500)
	for _, c := range []struct {
		kind, text string
		want       []string
	}{
		{"term", "The Quick  quick, brown-fox", []string{"the", "quick", "brown", "fox"}},
		{"term", "", nil},
		{"term", "Sécurité d'accès acr.azurecr.io", []string{"sécurité", "securite", "d'accès", "d'acces", "accès", "acces", "acr.azurecr.io", "acr", "azurecr", "io"}},
		{"fulltext", "The cats are running", []string{"cat", "run", "runing"}},
		{"ngram", "quick brown fox", []string{"quick", "quick brown", "quick brown fox", "brown", "brown fox", "fox"}},
	} {
		if got := words(c.kind, c.text); !slices.Equal(got, c.want) {
			t.Errorf("%s %q: %q, want %q", c.kind, c.text, got, c.want)
		}
	}
	a, b := words("term", long+"1"), words("term", long+"2")
	if len(a[0]) > 1000 || a[0] == b[0] || !slices.Equal(a, queryWords("term", long+"1")[0]) {
		t.Errorf("long words: %q, %q", a, b)
	}
}

func TestSearch(t *testing.T) {
	found := func(kind, text, query string) bool {
		have := words(kind, text)
		for _, forms := range queryWords(kind, query) {
			if !slices.ContainsFunc(forms, func(f string) bool { return slices.Contains(have, f) }) {
				return false
			}
		}
		return true
	}
	for _, c := range []struct {
		kind, text, query string
		want              bool
	}{
		{"term", "Sécurité routière", "securite", true},
		{"term", "SECURITE", "sécurité", true},
		{"term", "Système d'inscription", "inscription", true},
		{"term", "Système d’inscription", "l'inscription", true},
		{"term", "registry.azurecr.io/gt/web:1.0", "azurecr web", true},
		{"term", "registry.azurecr.io", "azure", false},
		{"term", "Œuvres", "oeuvres", true},
		{"term", "les permis", "permi", false},
		{"fulltext", "Gestion des végétaux", "vegetal", true},
		{"fulltext", "Suivi de la vérification", "vérifications", true},
		{"fulltext", "Gestion des taxis", "la gestion du taxi", true},
		{"fulltext", "Gestion des taxis", "gestion des permis", false},
		{"fulltext", "Denial of service", "denials", true},
		{"fulltext", "The cats are running", "run cat", true},
	} {
		if got := found(c.kind, c.text, c.query); got != c.want {
			t.Errorf("%s %q in %q: %v; %q, %q", c.kind, c.query, c.text, got, words(c.kind, c.text), queryWords(c.kind, c.query))
		}
	}
}

// The requests share the filters of bleve: go test -race sees whether one of them keeps something.
func TestWordsTogether(t *testing.T) {
	var running sync.WaitGroup
	for _, kind := range []string{"term", "fulltext", "ngram"} {
		text := "Sécurité d'accès: the cats are running, les chevaux couraient"
		want := words(kind, text)
		for range 4 {
			running.Go(func() {
				for range 200 {
					if got := words(kind, text); !slices.Equal(got, want) {
						t.Errorf("%s: %q", kind, got)
						return
					}
				}
			})
		}
	}
	running.Wait()
}

func TestTraceKeepsTheFirst(t *testing.T) {
	var tr Trace
	ctx := tracer{}.TraceBatchStart(WithTrace(t.Context(), &tr), nil, pgx.TraceBatchStartData{})
	for range 1000 {
		tracer{}.TraceBatchQuery(ctx, nil, pgx.TraceBatchQueryData{SQL: "SELECT 1"})
	}
	if r := ctx.Value(runningKey{}).(*running); len(r.statements) != maxStatements {
		t.Errorf("%d statements in memory", len(r.statements))
	}
	tracer{}.TraceBatchEnd(ctx, nil, pgx.TraceBatchEndData{})
	if first, count, _ := tr.Statements(); len(first) != maxStatements || count != 1000 {
		t.Errorf("%d statements, %d in all", len(first), count)
	}
}
