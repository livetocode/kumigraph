package plan

import (
	"fmt"

	"github.com/livetocode/kumigraph/model"
	"github.com/livetocode/kumigraph/schema"
)

// Action is what somebody wants to do with nodes. Each one has its own rule in @auth.
type Action int

// The actions.
const (
	Read Action = iota
	Add
	Update
	Delete
	CheckPassword
)

// Access says what one request may do: the rules of @auth, applied to the claims of its token. Without rules everything
// is allowed. It is for a single goroutine.
type Access struct {
	model  *model.Model
	rules  map[string]*schema.AuthContainer // by the name of the type in Dgraph
	claims map[string]any
	guards map[action]*Guard
}

type action struct {
	t *model.Type
	a Action
}

// NewAccess prepares the access of a request. rules come from schema.Rules, and claims from its token, if it has one.
func NewAccess(m *model.Model, rules map[string]*schema.AuthContainer, claims map[string]any) *Access {
	return &Access{model: m, rules: rules, claims: claims, guards: map[action]*Guard{}}
}

// Guard is the condition that a node must meet.
type Guard struct {
	Expr Expr // nil: every node
	// Denied: no node at all, whatever the data.
	Denied bool
}

// Hides tells whether somebody may be unable to see some nodes of t. Then an error must not say that a node exists.
func (a *Access) Hides(t *model.Type) bool {
	r := a.rules[t.DgraphName]
	return r != nil && r.Query != nil
}

// Guard returns the condition on the nodes of t for one action. For an interface or a union, each member has its own.
func (a *Access) Guard(t *model.Type, do Action) (*Guard, error) {
	if len(a.rules) == 0 {
		return &Guard{}, nil
	}
	key := action{t, do}
	if g := a.guards[key]; g != nil {
		return g, nil
	}
	g, err := a.guard(t, do)
	if err != nil {
		return nil, err
	}
	a.guards[key] = g
	return g, nil
}

func (a *Access) guard(t *model.Type, do Action) (*Guard, error) {
	if !t.Interface {
		v, err := a.eval(a.rule(t, do))
		if err != nil {
			return nil, fmt.Errorf("the rules of %s: %w", t.Name, err)
		}
		switch v.state {
		case yes:
			return &Guard{}, nil
		case maybe:
			return &Guard{Expr: v.expr}, nil
		}
		return &Guard{Expr: Or{}, Denied: true}, nil
	}
	out, open, denied := ByType{}, true, len(t.Members) > 0
	for _, mt := range t.Members {
		g, err := a.Guard(mt, do)
		if err != nil {
			return nil, err
		}
		out[mt.Name] = g.Expr
		open, denied = open && g.Expr == nil, denied && g.Denied
	}
	if open {
		return &Guard{}, nil
	}
	return &Guard{Expr: out, Denied: denied}, nil
}

func (a *Access) rule(t *model.Type, do Action) *schema.RuleNode {
	r := a.rules[t.DgraphName]
	if r == nil {
		return nil
	}
	switch do {
	case Add:
		return r.Add
	case Update:
		return r.Update
	case Delete:
		return r.Delete
	case CheckPassword:
		return r.Password
	}
	return r.Query
}

// verdict is the value of a rule before the nodes are known.
type verdict struct {
	state state
	expr  Expr // for maybe
	// partial: a part of the rule could not be decided, because the token lacks a variable. The rest may still allow
	// nodes, but the opposite of the rule is unknown, so that `not` refuses.
	partial bool
}

type state int

const (
	no state = iota
	yes
	maybe
)

// eval follows EvaluateStatic of Dgraph (graphql/schema/auth.go), with one difference: `not` is right for a rule made of
// several others, where Dgraph may let in those that the rule wants out.
func (a *Access) eval(n *schema.RuleNode) (verdict, error) {
	switch {
	case n == nil:
		return verdict{state: yes}, nil
	case len(n.Or) > 0:
		out, or := verdict{state: no}, Or{}
		for _, r := range n.Or {
			v, err := a.eval(r)
			if err != nil {
				return v, err
			}
			switch v.state {
			case yes:
				return verdict{state: yes}, nil
			case maybe:
				or = append(or, v.expr)
			}
			out.partial = out.partial || v.partial
		}
		if len(or) > 0 {
			out.state, out.expr = maybe, or
		}
		return out, nil
	case len(n.And) > 0:
		out, and, refused := verdict{state: yes}, And{}, false
		for _, r := range n.And {
			v, err := a.eval(r)
			if err != nil {
				return v, err
			}
			switch v.state {
			case no:
				refused = true
			case maybe:
				and = append(and, v.expr)
			}
			out.partial = out.partial || v.partial
		}
		if refused {
			out.state = no
		} else if len(and) > 0 {
			out.state, out.expr = maybe, and
		}
		return out, nil
	case n.Not != nil:
		v, err := a.eval(n.Not)
		if err != nil || v.partial {
			return verdict{state: no, partial: true}, err
		}
		switch v.state {
		case yes:
			return verdict{state: no}, nil
		case maybe:
			return verdict{state: maybe, expr: Not{v.expr}}, nil
		}
		return verdict{state: yes}, nil
	case n.RBACRule != nil:
		if n.RBACRule.EvaluateRBACRule(a.claims) == schema.Positive {
			return verdict{state: yes}, nil
		}
		return verdict{state: no}, nil
	case n.Rule != nil:
		for _, v := range n.Variables {
			if a.claims[v.Variable] == nil {
				return verdict{state: no, partial: true}, nil
			}
		}
		// each level that the rule names must exist, and the rule sees all the nodes
		s := selector{m: a.model, strict: true}
		node, err := s.selection(schema.AuthFor(n.Rule, a.claims), cascade{"__all__"}, Read)
		if err != nil {
			return verdict{}, err
		}
		return verdict{state: maybe, expr: Matches{node}}, nil
	}
	return verdict{}, fmt.Errorf("empty rule")
}
