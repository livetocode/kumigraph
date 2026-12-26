package postgres

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/livetocode/kumigraph/model"
	"github.com/livetocode/kumigraph/plan"
	"github.com/livetocode/kumigraph/schema"
)

// The maps are stored as JSON, in the form that they have in GraphQL. The two filters of a Point need no
// extension; the ones of the polygons are refused.

const earthRadius = 6371000.0 // meters, the one of Dgraph

func (b *builder) geo(e plan.Compare, f *model.Field, a string) {
	arg, _ := e.Args[0].(map[string]any)
	part := func(name string) string { return "(" + col(a, f) + "->>'" + name + "')::float8" }
	number := func(v any) string {
		n, err := strconv.ParseFloat(fmt.Sprint(v), 64)
		if err != nil {
			b.fail("%s: %v", f, err)
		}
		return b.arg(n) + "::float8"
	}
	switch {
	case f.Geo == "Point" && e.Op == "near":
		center, _ := arg["coordinate"].(map[string]any)
		lat, lng := number(center["latitude"]), number(center["longitude"])
		// the haversine formula
		b.w("2 * ", number(earthRadius), " * asin(sqrt(least(1, sin(radians(", part("latitude"), " - ", lat, ") / 2) ^ 2 + cos(radians(", lat,
			")) * cos(radians(", part("latitude"), ")) * sin(radians(", part("longitude"), " - ", lng, ") / 2) ^ 2))) <= ", number(arg["distance"]))
	case f.Geo == "Point" && e.Op == "within":
		polygon, _ := arg["polygon"].(map[string]any)
		rings := objects(polygon["coordinates"])
		if len(rings) == 0 || len(objects(rings[0]["points"])) == 0 {
			b.fail("%s: the polygon has no points", f)
			return
		}
		var points []string
		for _, p := range objects(rings[0]["points"]) {
			points = append(points, fmt.Sprintf("(%v,%v)", p["longitude"], p["latitude"]))
		}
		b.w(b.arg("("+strings.Join(points, ",")+")"), "::text::polygon @> point(", part("longitude"), ", ", part("latitude"), ")")
	default:
		b.fail("%s: the filter %s of a %s is not supported yet", f, e.Op, f.Geo)
	}
}

// geoObject writes the fields that the selection asks of a map.
func geoObject(out []byte, typ string, v any, f schema.Field) []byte {
	if l, ok := v.([]any); ok {
		out = append(out, '[')
		for i, e := range l {
			if i > 0 {
				out = append(out, ',')
			}
			out = geoObject(out, typ, e, f)
		}
		return append(out, ']')
	}
	obj, _ := v.(map[string]any)
	below := map[string]string{"MultiPolygon": "Polygon", "Polygon": "PointList", "PointList": "Point"}[typ]
	out = append(out, '{')
	seen := map[string]bool{}
	for _, c := range f.SelectionSet() {
		if c.Skip() || !c.Include() || seen[c.ResponseName()] {
			continue
		}
		if len(seen) > 0 {
			out = append(out, ',')
		}
		seen[c.ResponseName()] = true
		out = append(strconv.AppendQuote(out, c.ResponseName()), ':')
		switch {
		case c.Name() == schema.Typename:
			out = strconv.AppendQuote(out, typ)
		case typ == "Point":
			out = fmt.Append(out, obj[c.Name()])
		default:
			out = geoObject(out, below, obj[c.Name()], c)
		}
	}
	return append(out, '}')
}

// geoJSON turns the form of the exports of Dgraph into the one of GraphQL.
func geoJSON(typ, text string) (any, error) {
	var in struct{ Coordinates any }
	d := json.NewDecoder(strings.NewReader(strings.ReplaceAll(text, "'", `"`)))
	d.UseNumber()
	if err := d.Decode(&in); err != nil {
		return nil, err
	}
	list := func(v any, key string, each func(any) any) any {
		l, _ := v.([]any)
		out := make([]any, len(l))
		for i, e := range l {
			out[i] = each(e)
		}
		return map[string]any{key: out}
	}
	point := func(v any) any {
		if p, _ := v.([]any); len(p) >= 2 {
			return map[string]any{"longitude": p[0], "latitude": p[1]}
		}
		return nil
	}
	ring := func(v any) any { return list(v, "points", point) }
	polygon := func(v any) any { return list(v, "coordinates", ring) }
	var out any
	switch typ {
	case "Point":
		out = point(in.Coordinates)
	case "Polygon":
		out = polygon(in.Coordinates)
	default:
		out = list(in.Coordinates, "polygons", polygon)
	}
	return json.Marshal(out)
}

// toGeoJSON is the opposite of geoJSON, with the quotes of Dgraph.
func toGeoJSON(typ, text string) (string, error) {
	var in map[string]any
	d := json.NewDecoder(strings.NewReader(text))
	d.UseNumber()
	if err := d.Decode(&in); err != nil {
		return "", err
	}
	list := func(v any, key string, each func(any) any) any {
		m, _ := v.(map[string]any)
		out := []any{}
		for _, e := range objects(m[key]) {
			out = append(out, each(e))
		}
		return out
	}
	point := func(v any) any { p, _ := v.(map[string]any); return []any{p["longitude"], p["latitude"]} }
	ring := func(v any) any { return list(v, "points", point) }
	polygon := func(v any) any { return list(v, "coordinates", ring) }
	out := struct {
		Type        string `json:"type"`
		Coordinates any    `json:"coordinates"`
	}{Type: typ}
	switch typ {
	case "Point":
		out.Coordinates = point(in)
	case "Polygon":
		out.Coordinates = polygon(in)
	default:
		out.Coordinates = list(in, "polygons", polygon)
	}
	b, err := json.Marshal(out)
	return strings.ReplaceAll(string(b), `"`, "'"), err
}
