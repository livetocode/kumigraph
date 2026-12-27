package server

import (
	"strings"

	"github.com/livetocode/kumigraph/plan"
	"github.com/livetocode/kumigraph/schema"
)

// Check tells, without a database, whether a request would be refused. invalid comes from the validation that Dgraph has
// too, and refused from Kumigraph alone. The rules of @auth are not looked at: they need a token.
func (s *Server) Check(req *schema.Request) (invalid, refused error) {
	op, err := s.Schema.Operation(req)
	if err != nil && strings.Contains(err.Error(), schema.OneFunction) {
		return nil, err
	}
	if err != nil {
		return err, nil
	}
	access := plan.NewAccess(s.Store.Model, nil, nil)
	read := func(n *plan.Node, err error) error {
		if err == nil {
			n.Password = nil // it is compared before the query
			_, _, err = s.Store.Query(n)
		}
		return err
	}
	for _, q := range op.Queries() {
		if q.Skip() || !q.Include() || q.QueryType() == schema.SchemaQuery {
			continue
		}
		if err := read(plan.Build(access, q)); err != nil {
			return nil, err
		}
	}
	for _, m := range op.Mutations() {
		if m.Name() == schema.Typename {
			continue
		}
		var filter any
		switch m.MutationType() {
		case schema.UpdateMutation:
			in, _ := m.ArgValue(schema.InputArgName).(map[string]any)
			filter = in[schema.FilterArgName]
		case schema.DeleteMutation:
			filter = m.ArgValue(schema.FilterArgName)
		}
		if f, ok := filter.(map[string]any); ok {
			t := s.Store.Model.Types[m.MutatedType().Name()]
			e, err := plan.Filter(t, f)
			if err := read(&plan.Node{Type: t, Filter: e}, err); err != nil {
				return nil, err
			}
		}
		m.QueryField() // it gives the @cascade of the mutation to the payload
		for _, f := range m.SelectionSet() {
			switch f.Name() {
			case schema.Typename, schema.NumUid, schema.Msg:
			default:
				if err := read(plan.Select(access, f)); err != nil {
					return nil, err
				}
			}
		}
	}
	return nil, nil
}
