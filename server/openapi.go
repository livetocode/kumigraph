package server

import (
	_ "embed"
	"encoding/json"
	"net/http"

	"gopkg.in/yaml.v3"
)

//go:embed openapi.yaml
var openapiYAML []byte

// openapi is the description of the addresses of this server, in JSON, for the tools that read OpenAPI.
func openapi() ([]byte, error) {
	var doc map[string]any
	if err := yaml.Unmarshal(openapiYAML, &doc); err != nil {
		return nil, err
	}
	if info, ok := doc["info"].(map[string]any); ok {
		info["version"] = Version
	}
	return json.Marshal(doc)
}

// describe answers /openapi.json. It has nothing of the data nor of the schema, so everybody may read it.
func (a *Admin) describe(w http.ResponseWriter, _ *http.Request) {
	a.cors(w)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(a.openapi) // the client is gone
}
