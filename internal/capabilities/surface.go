package capabilities

import (
	_ "embed"
	"encoding/json"
)

// Surface is what one MCP resource or prompt declares in mcp_surface.json.
type Surface struct {
	Profiles []string `json:"profile"`
	Template bool     `json:"template"` // a resource addressed by a URI template
	Requires []string `json:"requires"` // the tools a prompt asks the agent to call
}

//go:embed mcp_surface.json
var rawSurface []byte

var surface = loadSurface()

func loadSurface() (out struct {
	Resources map[string]Surface `json:"resources"`
	Prompts   map[string]Surface `json:"prompts"`
}) {
	if err := json.Unmarshal(rawSurface, &out); err != nil {
		panic("capabilities: mcp_surface.json: " + err.Error())
	}
	return out
}

// Resources returns the declared MCP resources, by URI or URI template.
func Resources() map[string]Surface { return surface.Resources }

// Prompts returns the declared MCP prompts, by name.
func Prompts() map[string]Surface { return surface.Prompts }

// RefuseSurface is Refuse for a resource (by URI or template) or a prompt (by
// name); nil for a name that is not declared. A prompt goes with the tools it
// asks for: without one of them it is not offered either.
func RefuseSurface(name string, readOnly bool, profile string) *Refusal {
	declared, ok := surface.Resources[name]
	if !ok {
		if declared, ok = surface.Prompts[name]; !ok {
			return nil
		}
	}
	for _, tool := range declared.Requires {
		c, known := registry[tool]
		if !known {
			continue
		}
		if refused := Refuse(c, readOnly, profile); refused != nil {
			refused.Error = name + " needs a tool this server does not offer: " + refused.Error
			return refused
		}
	}
	return Refuse(Capability{Name: name, Class: "read", Profiles: declared.Profiles}, readOnly, profile)
}
