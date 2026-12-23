package capabilities

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"testing"
)

func TestRegistryMatchesTheManifest(t *testing.T) {
	data, err := os.ReadFile("../../parity.json")
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		MCPTools         []string        `json:"mcp_tools"`
		HTTPRoutes       []string        `json:"http_routes"`
		ToolCapabilities json.RawMessage `json:"tool_capabilities"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	var want, got map[string]any
	if err := json.Unmarshal(manifest.ToolCapabilities, &want); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Error("tool_capabilities.json differs from parity.json")
	}
	names := Names()
	slices.Sort(names)
	slices.Sort(manifest.MCPTools)
	if !slices.Equal(names, manifest.MCPTools) {
		t.Errorf("registry = %v, want every MCP tool", names)
	}
	open := []string{"GET /health"} // no tool stands behind it
	for _, route := range manifest.HTTPRoutes {
		if _, ok := ForRoute(route); !ok && !slices.Contains(open, route) {
			t.Errorf("no tool claims route %s, so read-only mode cannot judge it", route)
		}
	}
}

func TestRefuse(t *testing.T) {
	for _, tc := range []struct {
		tool, profile string
		readOnly      bool
		want          string
	}{
		{"recall", "core", true, ""},
		{"remember", "core", false, ""},
		{"remember", "core", true, "read_only"},
		{"maintenance_tick", "full", true, "read_only"},
		{"diary_read", "core", false, "not_in_profile"},
		{"nuke", "core", true, "read_only"}, // the reason that cannot be configured away comes first
	} {
		c, ok := For(tc.tool)
		if !ok {
			t.Fatalf("%s is not registered", tc.tool)
		}
		got := ""
		if r := Refuse(c, tc.readOnly, tc.profile); r != nil {
			got = r.Code
		}
		if got != tc.want {
			t.Errorf("Refuse(%s, %v, %s) = %q, want %q", tc.tool, tc.readOnly, tc.profile, got, tc.want)
		}
	}
}

func TestEnvironment(t *testing.T) {
	for value, want := range map[string]bool{"": false, "0": false, "1": true, "true": true} {
		t.Setenv(ReadOnlyEnv, value)
		if got := ReadOnlyFromEnv(); got != want {
			t.Errorf("%s=%q → %v", ReadOnlyEnv, value, got)
		}
	}
	if _, err := CheckProfile("tiny"); err == nil {
		t.Error("an unknown profile was accepted")
	}
}
