package mcpserver

import (
	"context"
	_ "embed"
	"encoding/json"
	"slices"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/nexusriot/ai-houkai-go/internal/capabilities"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

// Ready-made requests a user can pick, as slash commands in many clients.
//
// A prompt says which tools to call; it does no work and quotes no memory. The
// texts are in mcp_prompts.json, and which mode offers which is declared in
// capabilities/mcp_surface.json.

type promptArgument struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Required    bool   `json:"required"`
	// Text is what an optional argument puts into the template: the words
	// around it come along, and go when it is not given.
	Text string `json:"text"`
}

type promptSpec struct {
	Description string           `json:"description"`
	Arguments   []promptArgument `json:"arguments"`
	Template    string           `json:"template"`
}

//go:embed mcp_prompts.json
var rawPrompts []byte

var promptSpecs = func() map[string]promptSpec {
	out := map[string]promptSpec{}
	if err := json.Unmarshal(rawPrompts, &out); err != nil {
		panic("mcpserver: mcp_prompts.json: " + err.Error())
	}
	return out
}()

func init() { registerSurface(addPrompts) }

func addPrompts(s *server.MCPServer, store *memory.MemoryStore, o *options) {
	for name, spec := range promptSpecs {
		opts := []mcp.PromptOption{mcp.WithPromptDescription(spec.Description)}
		for _, a := range spec.Arguments {
			arg := []mcp.ArgumentOption{mcp.ArgumentDescription(a.Description)}
			if a.Required {
				arg = append(arg, mcp.RequiredArgument())
			}
			opts = append(opts, mcp.WithArgument(a.Name, arg...))
		}
		s.AddPrompt(mcp.NewPrompt(name, opts...), func(_ context.Context, req mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			if err := o.checkSurface(store, name); err != nil {
				return nil, err
			}
			text, err := spec.render(req.Params.Arguments)
			if err != nil {
				return nil, err
			}
			return mcp.NewGetPromptResult(spec.Description, []mcp.PromptMessage{
				mcp.NewPromptMessage(mcp.RoleUser, mcp.NewTextContent(text))}), nil
		})
	}
	// Applied to the answer for the reason given in addResources.
	o.hooks.AddAfterListPrompts(func(_ context.Context, _ any, _ *mcp.ListPromptsRequest, res *mcp.ListPromptsResult) {
		res.Prompts = slices.DeleteFunc(res.Prompts, func(p mcp.Prompt) bool {
			return capabilities.RefuseSurface(p.Name, store.ReadOnly(), o.profile) != nil
		})
	})
}

// render fills the template with what was given.
func (p promptSpec) render(given map[string]string) (string, error) {
	var missing, unknown []string
	for _, a := range p.Arguments {
		if _, ok := given[a.Name]; a.Required && !ok {
			missing = append(missing, a.Name)
		}
	}
	if len(missing) > 0 {
		return "", invalidParams("Missing required arguments: %s", quotedList(missing, "{", "}"))
	}
	for name := range given {
		if !slices.ContainsFunc(p.Arguments, func(a promptArgument) bool { return a.Name == name }) {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return "", invalidParams("unknown arguments: %s", quotedList(unknown, "[", "]"))
	}
	// One pass over the template, so a value that holds a placeholder of its
	// own is quoted, not filled in.
	var pairs []string
	for _, a := range p.Arguments {
		part, hole := "", "{"+a.Name+"}"
		if value := given[a.Name]; value != "" {
			part = value
			if a.Text != "" {
				part = strings.ReplaceAll(a.Text, hole, value)
			}
		}
		pairs = append(pairs, hole, part)
	}
	return strings.NewReplacer(pairs...).Replace(p.Template), nil
}

// quotedList writes names the way upstream's messages do: 'a', 'b' in brackets.
func quotedList(names []string, open, end string) string {
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = "'" + n + "'"
	}
	return open + strings.Join(quoted, ", ") + end
}
