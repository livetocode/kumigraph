package schema

import (
	"sync"

	"github.com/dgraph-io/gqlparser/v2/ast"
)

// prepared is a request that is parsed, validated and expanded, before the values of its variables. It is shared by the
// requests with the same text, so nothing may write to it.
type prepared struct {
	op        *ast.OperationDefinition
	doc       *ast.QueryDocument
	fragments map[*ast.Field]string // interfaceImplFragFields of operation
}

// queryCache keeps the prepared requests. It has two generations: when the young one is full it becomes the old one, and
// the old one is forgotten. A request that is still used goes back to the young one. So the requests that a program builds
// with the values inside, each one different, cannot fill the memory nor drive the others out for long.
type queryCache struct {
	sync.Mutex
	young, old map[cacheKey]*prepared
	bytes      int // of text in young
}

type cacheKey struct{ query, operation string }

const (
	maxCachedQuery = 64 << 10 // bytes of text; a tree is some tens of times bigger
	maxGeneration  = 1 << 20
)

func (c *queryCache) get(k cacheKey) *prepared {
	c.Lock()
	defer c.Unlock()
	if p := c.young[k]; p != nil {
		return p
	}
	p := c.old[k]
	if p != nil {
		c.add(k, p)
	}
	return p
}

func (c *queryCache) put(k cacheKey, p *prepared) {
	if len(k.query) > maxCachedQuery {
		return
	}
	c.Lock()
	defer c.Unlock()
	c.add(k, p)
}

func (c *queryCache) add(k cacheKey, p *prepared) {
	if c.young == nil || c.bytes+len(k.query) > maxGeneration {
		c.old, c.young, c.bytes = c.young, map[cacheKey]*prepared{}, 0
	}
	if _, ok := c.young[k]; !ok {
		c.bytes += len(k.query)
	}
	c.young[k] = p
}

// cacheable is false when a directive has a variable: @skip and @include then change the selection, and @cascade is
// validated with its value.
func cacheable(doc *ast.QueryDocument) bool {
	for _, op := range doc.Operations {
		if !fixed(op.Directives) || !fixedSelection(op.SelectionSet) {
			return false
		}
	}
	for _, f := range doc.Fragments {
		if !fixed(f.Directives) || !fixedSelection(f.SelectionSet) {
			return false
		}
	}
	return true
}

func fixedSelection(set ast.SelectionSet) bool {
	for _, s := range set {
		ok := false
		switch s := s.(type) {
		case *ast.Field:
			ok = fixed(s.Directives) && fixedSelection(s.SelectionSet)
		case *ast.InlineFragment:
			ok = fixed(s.Directives) && fixedSelection(s.SelectionSet)
		case *ast.FragmentSpread:
			ok = fixed(s.Directives)
		}
		if !ok {
			return false
		}
	}
	return true
}

func fixed(l ast.DirectiveList) bool {
	for _, d := range l {
		for _, a := range d.Arguments {
			if !literal(a.Value) {
				return false
			}
		}
	}
	return true
}

func literal(v *ast.Value) bool {
	if v == nil {
		return true
	}
	if v.Kind == ast.Variable {
		return false
	}
	for _, c := range v.Children {
		if !literal(c.Value) {
			return false
		}
	}
	return true
}
