package mcpserver

import (
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/nexusriot/ai-houkai-go/internal/capabilities"
)

// The MCP prompts: what they render to and who is offered them.

const awkward = "a {brace}, a \"quote\", {0} and %s\nand a second line"

func renderPrompt(t *testing.T, s *server.MCPServer, name string, args map[string]string) (string, *rpcError) {
	t.Helper()
	var res struct {
		Messages []struct {
			Role    string `json:"role"`
			Content struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"messages"`
	}
	if e := rpc(t, s, "prompts/get", map[string]any{"name": name, "arguments": args}, &res); e != nil {
		return "", e
	}
	if len(res.Messages) != 1 || res.Messages[0].Role != "user" || res.Messages[0].Content.Type != "text" {
		t.Fatalf("%s rendered %+v", name, res.Messages)
	}
	return res.Messages[0].Content.Text, nil
}

func listedPrompts(t *testing.T, s *server.MCPServer) map[string]mcp.Prompt {
	t.Helper()
	var res struct {
		Prompts []mcp.Prompt `json:"prompts"`
	}
	if e := rpc(t, s, "prompts/list", nil, &res); e != nil {
		t.Fatal(e.Message)
	}
	out := map[string]mcp.Prompt{}
	for _, p := range res.Prompts {
		out[p.Name] = p
	}
	return out
}

func promptNames(prompts map[string]mcp.Prompt) []string {
	out := make([]string, 0, len(prompts))
	for name := range prompts {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func TestPromptRendersWithTheArgumentsItNeeds(t *testing.T) {
	s := New(newTestStore(t), "/p", "test")
	for name, spec := range promptSpecs {
		needed, all, anyRequired := map[string]string{}, map[string]string{}, false
		for _, a := range spec.Arguments {
			all[a.Name] = awkward
			if a.Required {
				needed[a.Name], anyRequired = awkward, true
			}
		}
		text, e := renderPrompt(t, s, name, needed)
		if e != nil {
			t.Fatalf("%s: %s", name, e.Message)
		}
		if strings.Contains(text, awkward) != anyRequired {
			t.Errorf("%s with what it needs: %q", name, text)
		}
		if strings.Contains(text, "{") && !anyRequired {
			t.Errorf("%s leaves a placeholder: %q", name, text)
		}
		everything, e := renderPrompt(t, s, name, all)
		if e != nil {
			t.Fatalf("%s: %s", name, e.Message)
		}
		if got := strings.Count(everything, awkward); got != len(spec.Arguments) {
			t.Errorf("%s quotes %d of %d arguments: %q", name, got, len(spec.Arguments), everything)
		}
		for _, tool := range capabilities.Prompts()[name].Requires {
			if !strings.Contains(everything, "`"+tool+"`") {
				t.Errorf("%s does not name %s", name, tool)
			}
		}
	}
}

func TestPromptListsItsArguments(t *testing.T) {
	offered := listedPrompts(t, New(newTestStore(t), "/p", "test"))
	for name, spec := range promptSpecs {
		got := offered[name]
		if got.Description != spec.Description || len(got.Arguments) != len(spec.Arguments) {
			t.Errorf("%s is listed as %+v", name, got)
			continue
		}
		for i, a := range spec.Arguments {
			if g := got.Arguments[i]; g.Name != a.Name || g.Description != a.Description || g.Required != a.Required {
				t.Errorf("%s argument %d = %+v, want %+v", name, i, g, a)
			}
		}
	}
}

func TestPromptMissingArgumentIsRefused(t *testing.T) {
	s := New(newTestStore(t), "/p", "test")
	for name, spec := range promptSpecs {
		if !slices.ContainsFunc(spec.Arguments, func(a promptArgument) bool { return a.Required }) {
			continue
		}
		if _, e := renderPrompt(t, s, name, nil); e == nil || !strings.Contains(e.Message, "Missing required arguments: {'") {
			t.Errorf("%s without arguments: %+v", name, e)
		}
	}
}

func TestPromptUnknownArgumentIsRefused(t *testing.T) {
	s := New(newTestStore(t), "/p", "test")
	_, e := renderPrompt(t, s, "recall-first", map[string]string{"task": "x", "tsk": "y"})
	if e == nil || !strings.Contains(e.Message, "unknown arguments: ['tsk']") {
		t.Errorf("an unknown argument: %+v", e)
	}
}

func TestPromptQuotesAPlaceholderInAValue(t *testing.T) {
	s := New(newTestStore(t), "/p", "test")
	text, e := renderPrompt(t, s, "remember-decision", map[string]string{"decision": "use {rationale}", "rationale": "because {decision}"})
	if e != nil {
		t.Fatal(e.Message)
	}
	if !strings.Contains(text, "use {rationale}") || !strings.Contains(text, "because {decision}") {
		t.Errorf("a value was filled in: %q", text)
	}
}

func TestPromptToolsExist(t *testing.T) {
	if got, want := promptNames(listedPrompts(t, New(newTestStore(t), "/p", "test"))), len(capabilities.Prompts()); len(got) != want {
		t.Errorf("offered %v, declared %d", got, want)
	}
	for name, declared := range capabilities.Prompts() {
		if _, ok := promptSpecs[name]; !ok {
			t.Errorf("%s is declared and has no text", name)
		}
		for _, tool := range declared.Requires {
			if _, ok := capabilities.For(tool); !ok {
				t.Errorf("%s needs %s, which is not a tool", name, tool)
			}
		}
	}
}

func TestPromptProfiles(t *testing.T) {
	store := newTestStore(t)
	core := New(store, "/p", "test", WithProfile(capabilities.ProfileCore))
	if got := promptNames(listedPrompts(t, core)); !slices.Equal(got, []string{"checkpoint-session", "recall-first"}) {
		t.Errorf("core offers %v", got)
	}
	if _, e := renderPrompt(t, core, "curate-topic", map[string]string{"topic": "x"}); e == nil ||
		!strings.Contains(e.Message, "is not in the 'core' tool profile") {
		t.Errorf("curate-topic in core: %+v", e)
	}
	for _, profile := range []string{"standard", capabilities.ProfileFull} {
		if got := listedPrompts(t, New(store, "/p", "test", WithProfile(profile))); len(got) != len(promptSpecs) {
			t.Errorf("%s offers %v", profile, promptNames(got))
		}
	}
}

func TestReadOnlyOffersThePromptsThatNeedNoWrite(t *testing.T) {
	store := newTestStore(t)
	store.EnterReadOnly()
	s := New(store, "/p", "test")
	if got := promptNames(listedPrompts(t, s)); !slices.Equal(got, []string{"recall-first", "what-do-you-know"}) {
		t.Errorf("a read-only server offers %v", got)
	}
	_, e := renderPrompt(t, s, "checkpoint-session", nil)
	if e == nil || !strings.Contains(e.Message, "checkpoint-session needs a tool this server does not offer: "+
		"checkpoint is not available: this server is read-only") {
		t.Errorf("checkpoint-session read-only: %+v", e)
	}
}
