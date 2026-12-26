package parity

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/capabilities"
	"github.com/nexusriot/ai-houkai-go/internal/mcpserver"
)

// goMCPList asks a full-profile server for one of its lists and decodes the
// entries under key.
func goMCPList(t *testing.T, method, key string, out any) {
	t.Helper()
	s := mcpserver.New(newStore(t), "/p", "parity")
	req, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method})
	rb, _ := json.Marshal(s.HandleMessage(context.Background(), req))
	var env struct {
		Error  any                        `json:"error"`
		Result map[string]json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(rb, &env); err != nil || env.Error != nil {
		t.Fatalf("%s: %v %v", method, err, env.Error)
	}
	if err := json.Unmarshal(env.Result[key], out); err != nil {
		t.Fatalf("%s: %v in %s", method, err, rb)
	}
}

func TestMCPResourcesAndPromptsMatchManifest(t *testing.T) {
	m := loadManifest(t)
	var resources []struct {
		URI string `json:"uri"`
	}
	var templates []struct {
		URITemplate string `json:"uriTemplate"`
	}
	var prompts []struct {
		Name string `json:"name"`
	}
	goMCPList(t, "resources/list", "resources", &resources)
	goMCPList(t, "resources/templates/list", "resourceTemplates", &templates)
	goMCPList(t, "prompts/list", "prompts", &prompts)
	var uris, tmpls, names []string
	for _, r := range resources {
		uris = append(uris, r.URI)
	}
	for _, r := range templates {
		tmpls = append(tmpls, r.URITemplate)
	}
	for _, p := range prompts {
		names = append(names, p.Name)
	}
	for _, c := range []struct {
		what      string
		got, want []string
	}{
		{"mcp_resources", uris, m.MCPResources},
		{"mcp_resource_templates", tmpls, m.MCPTemplates},
		{"mcp_prompts", names, m.MCPPrompts},
	} {
		sort.Strings(c.got)
		if !slices.Equal(c.got, c.want) {
			t.Errorf("%s: the server offers %v, parity.json lists %v", c.what, c.got, c.want)
		}
	}
}

// The declarations (which profile offers what, which tools a prompt needs)
// name exactly what the manifest lists, and a profile list is always a tail of
// core, standard, full: a larger profile never offers less.
func TestMCPSurfaceIsDeclared(t *testing.T) {
	m := loadManifest(t)
	var fixed, templates, prompts []string
	for uri, d := range capabilities.Resources() {
		if d.Template {
			templates = append(templates, uri)
		} else {
			fixed = append(fixed, uri)
		}
	}
	for name := range capabilities.Prompts() {
		prompts = append(prompts, name)
	}
	for _, c := range []struct {
		what      string
		got, want []string
	}{
		{"resources", fixed, m.MCPResources},
		{"resource templates", templates, m.MCPTemplates},
		{"prompts", prompts, m.MCPPrompts},
	} {
		sort.Strings(c.got)
		if !slices.Equal(c.got, c.want) {
			t.Errorf("mcp_surface.json declares the %s %v, parity.json lists %v", c.what, c.got, c.want)
		}
	}
	all := capabilities.Profiles
	for _, group := range []map[string]capabilities.Surface{capabilities.Resources(), capabilities.Prompts()} {
		for name, d := range group {
			if n := len(d.Profiles); n == 0 || n > len(all) || !slices.Equal(d.Profiles, all[len(all)-n:]) {
				t.Errorf("%s: profiles %v", name, d.Profiles)
			}
			for _, tool := range d.Requires {
				if !slices.Contains(m.MCPTools, tool) {
					t.Errorf("%s requires %s, which the manifest does not list", name, tool)
				}
			}
		}
	}
}

// The prompts' arguments are part of the surface: same names, in the same
// order, with the same required flags as the texts file says.
func TestMCPPromptArgumentsMatchTheirTexts(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "mcpserver", "mcp_prompts.json"))
	if err != nil {
		t.Fatal(err)
	}
	type argument struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		Required    bool   `json:"required"`
	}
	var texts map[string]struct {
		Description string     `json:"description"`
		Arguments   []argument `json:"arguments"`
	}
	if err := json.Unmarshal(raw, &texts); err != nil {
		t.Fatal(err)
	}
	var offered []struct {
		Name        string     `json:"name"`
		Description string     `json:"description"`
		Arguments   []argument `json:"arguments"`
	}
	goMCPList(t, "prompts/list", "prompts", &offered)
	if len(offered) != len(texts) {
		t.Fatalf("%d prompts offered, %d have a text", len(offered), len(texts))
	}
	for _, p := range offered {
		want, ok := texts[p.Name]
		if !ok || p.Description != want.Description || !slices.Equal(p.Arguments, want.Arguments) {
			t.Errorf("%s: offered %+v, the text says %+v", p.Name, p, want)
		}
	}
}
