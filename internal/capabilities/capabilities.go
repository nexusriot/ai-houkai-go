// Package capabilities says what each remote tool may do, and which mode lets
// it run.
//
// One declaration per tool (tool_capabilities.json, mirrored in the
// repository's parity.json) decides which tools a read-only server or a slim
// profile hides, which annotations an MCP client sees, and which refusal a
// gated call receives.
package capabilities

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
)

// Environment variables that choose the mode.
const (
	ReadOnlyEnv = "AI_HOUKAI_READ_ONLY"
	ProfileEnv  = "AI_HOUKAI_MCP_PROFILE"
)

// ProfileFull offers every tool; ProfileCore also shows fewer parameters.
const (
	ProfileCore = "core"
	ProfileFull = "full"
)

// Profiles lists the tool profiles, smallest first.
var Profiles = []string{ProfileCore, "standard", ProfileFull}

// Capability is what one tool may do.
type Capability struct {
	Name        string   `json:"-"`
	Class       string   `json:"class"` // read | write | maintenance
	Profiles    []string `json:"profile"`
	Routes      []string `json:"routes"`      // the HTTP routes offering the same operation
	Additive    bool     `json:"additive"`    // creates, never overwrites
	Destructive bool     `json:"destructive"` //
	Filesystem  bool     `json:"filesystem"`  // reaches paths outside the store
	Idempotent  bool     `json:"idempotent"`
	// CoreParams is what the core profile describes to a client; empty =
	// everything. The other parameters are accepted all the same.
	CoreParams []string `json:"core_params"`
}

// ReadOnly reports whether the tool changes nothing.
func (c Capability) ReadOnly() bool { return c.Class == "read" }

//go:embed tool_capabilities.json
var raw []byte

var registry, byRoute = load()

func load() (map[string]Capability, map[string]Capability) {
	tools := map[string]Capability{}
	if err := json.Unmarshal(raw, &tools); err != nil {
		panic("capabilities: tool_capabilities.json: " + err.Error())
	}
	routes := map[string]Capability{}
	for name, c := range tools {
		c.Name = name
		tools[name] = c
		for _, r := range c.Routes {
			routes[r] = c
		}
	}
	return tools, routes
}

// For returns the capability of a tool.
func For(tool string) (Capability, bool) {
	c, ok := registry[tool]
	return c, ok
}

// ForRoute returns the tool behind "METHOD /path/{param}"; false for plain
// liveness.
func ForRoute(route string) (Capability, bool) {
	c, ok := byRoute[route]
	return c, ok
}

// Names lists every declared tool.
func Names() []string {
	out := make([]string, 0, len(registry))
	for name := range registry {
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

// ReadOnlyFromEnv reports whether the environment asks for read-only mode.
func ReadOnlyFromEnv() bool {
	return slices.Contains([]string{"1", "true", "yes", "on"},
		strings.ToLower(strings.TrimSpace(os.Getenv(ReadOnlyEnv))))
}

// CheckProfile returns the named profile, "" meaning full. One that does not
// exist is an error, so a typo cannot silently widen what a client is offered.
func CheckProfile(name string) (string, error) {
	value := strings.ToLower(strings.TrimSpace(name))
	if value == "" {
		return ProfileFull, nil
	}
	if !slices.Contains(Profiles, value) {
		return "", fmt.Errorf("%s=%q — must be one of %s", ProfileEnv, value, strings.Join(Profiles, ", "))
	}
	return value, nil
}

// Refusal is why a server will not run a tool. Code is stable: clients branch
// on it.
type Refusal struct {
	Error string `json:"error"`
	Code  string `json:"code"`
	Hint  string `json:"hint"`
}

// Refuse returns why this mode will not run c, or nil when it will.
func Refuse(c Capability, readOnly bool, profile string) *Refusal {
	if readOnly && !c.ReadOnly() {
		return &Refusal{
			Error: c.Name + " is not available: this server is read-only",
			Code:  "read_only",
			Hint:  "restart it without --read-only (or " + ReadOnlyEnv + ") to allow changes",
		}
	}
	if !slices.Contains(c.Profiles, profile) {
		return &Refusal{
			Error: fmt.Sprintf("%s is not in the '%s' tool profile", c.Name, profile),
			Code:  "not_in_profile",
			Hint:  fmt.Sprintf("set %s=%s to offer it", ProfileEnv, c.Profiles[0]),
		}
	}
	return nil
}
