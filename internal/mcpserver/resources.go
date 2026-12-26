package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/nexusriot/ai-houkai-go/internal/capabilities"
	"github.com/nexusriot/ai-houkai-go/internal/fence"
	"github.com/nexusriot/ai-houkai-go/internal/hooks"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

// What a client can attach to a conversation without a tool call.
//
// Which profile offers what is declared in capabilities/mcp_surface.json.
// Reading a resource changes nothing: no access is counted, nothing is
// journaled. Stored text reaches the client fenced as recorded data, and cut to
// a budget, because a resource goes into the context whole.

const (
	mimeMarkdown = "text/markdown"
	mimeJSON     = "application/json"

	resourceScheme      = "houkai://"
	resourceTokenBudget = 800
	resourceRecent      = 20
	resourceDiary       = 10
	resourceMaxFacts    = 100
	resourceMaxName     = 200

	uriWakeup = resourceScheme + "wakeup"
	uriPinned = resourceScheme + "pinned"
	uriRecent = resourceScheme + "recent"
	uriStats  = resourceScheme + "stats"

	tmplMemory = resourceScheme + "memory/{id}"
	tmplDiary  = resourceScheme + "diary/{agent}"
	tmplFacts  = resourceScheme + "facts/{subject}"
)

var memoryIDPattern = regexp.MustCompile(`^[^\s/\\]{1,128}$`)

// JSON-RPC codes a refused read or prompt is meant to carry. mcp-go answers
// every handler error with "internal error", so today only the words reach the
// client; the code stays on the error for whoever can send it.
const (
	codeInvalidRequest = mcp.INVALID_REQUEST
	codeInvalidParams  = mcp.INVALID_PARAMS
	// "Invalid params" is what the protocol gives a resource that does not
	// exist since its 2026 revision, which retired -32002.
	codeResourceNotFound = mcp.INVALID_PARAMS
)

// surfaceError is why a resource was not read or a prompt not rendered.
type surfaceError struct {
	Code    int
	Message string
	Refusal *capabilities.Refusal // set when the mode does not offer it
}

func (e *surfaceError) Error() string { return e.Message }

func notFound(format string, args ...any) error {
	return &surfaceError{Code: codeResourceNotFound, Message: fmt.Sprintf(format, args...)}
}

func invalidParams(format string, args ...any) error {
	return &surfaceError{Code: codeInvalidParams, Message: fmt.Sprintf(format, args...)}
}

// checkSurface refuses a resource or prompt the mode does not offer.
func (o *options) checkSurface(store *memory.MemoryStore, name string) error {
	if refused := capabilities.RefuseSurface(name, store.ReadOnly(), o.profile); refused != nil {
		return &surfaceError{Code: codeInvalidRequest, Message: refused.Error, Refusal: refused}
	}
	return nil
}

func init() { registerSurface(addResources) }

func addResources(s *server.MCPServer, store *memory.MemoryStore, o *options) {
	// reader wraps a resource body: refused when the mode does not offer it,
	// read under the store lock like a tool call, and a refused value told as
	// such.
	reader := func(declared, mime string, body func(ctx context.Context, uri string) (string, error)) server.ResourceHandlerFunc {
		return func(ctx context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
			if err := o.checkSurface(store, declared); err != nil {
				return nil, err
			}
			o.lock.Lock()
			defer o.lock.Unlock()
			text, err := body(ctx, req.Params.URI)
			if err != nil {
				var known *surfaceError
				if !errors.As(err, &known) && memory.IsValidationError(err) {
					err = invalidParams("%s", err.Error())
				}
				return nil, err
			}
			return []mcp.ResourceContents{mcp.TextResourceContents{
				URI: req.Params.URI, MIMEType: mime, Text: text}}, nil
		}
	}
	fixed := func(uri, name, mime, description string, body func(context.Context) (string, error)) {
		s.AddResource(mcp.NewResource(uri, name, mcp.WithMIMEType(mime), mcp.WithResourceDescription(description)),
			reader(uri, mime, func(ctx context.Context, _ string) (string, error) { return body(ctx) }))
	}
	template := func(tmpl, name, mime, description string, body func(ctx context.Context, param string) (string, error)) {
		prefix := tmpl[:strings.Index(tmpl, "{")]
		s.AddResourceTemplate(
			mcp.NewResourceTemplate(tmpl, name, mcp.WithTemplateMIMEType(mime), mcp.WithTemplateDescription(description)),
			server.ResourceTemplateHandlerFunc(reader(tmpl, mime, func(ctx context.Context, uri string) (string, error) {
				return body(ctx, unquote(strings.TrimPrefix(uri, prefix)))
			})))
	}

	fixed(uriWakeup, "wakeup", mimeMarkdown, "Context to start a session with", func(ctx context.Context) (string, error) {
		cfg, err := hooks.LoadConfig()
		if err != nil {
			return "", err
		}
		pack, err := store.WakeupPack(ctx, memory.WakeupOpts{TokenBudget: cfg.WakeupTokenBudget})
		if err != nil {
			return "", err
		}
		if pack.Text == "" {
			return fence.Block(memory.WakeupHeader, ""), nil
		}
		return pack.Text, nil
	})

	fixed(uriPinned, "pinned", mimeMarkdown, "The memories pinned as standing instructions", func(ctx context.Context) (string, error) {
		mems, err := store.PinnedMemories(ctx)
		return resourceBlock("## Pinned memories", mems, memory.PackLine), err
	})

	fixed(uriRecent, "recent", mimeMarkdown, fmt.Sprintf("The %d newest memories, one line each", resourceRecent),
		func(ctx context.Context) (string, error) {
			mems, err := store.ListRecent(ctx, resourceRecent, false, false)
			return resourceBlock("## Recent memories", mems, oneLine), err
		})

	fixed(uriStats, "stats", mimeJSON, "The size and state of the store", func(ctx context.Context) (string, error) {
		// What the stats tool answers, so the two cannot drift apart.
		tool := s.GetTool("stats")
		if tool == nil {
			return "", errors.New("the stats tool is not registered")
		}
		res, err := tool.Handler(ctx, mcp.CallToolRequest{})
		if err != nil {
			return "", err
		}
		for _, c := range res.Content {
			if text, ok := c.(mcp.TextContent); ok {
				var out bytes.Buffer
				if err := json.Indent(&out, []byte(text.Text), "", "  "); err != nil {
					return "", err
				}
				return out.String(), nil
			}
		}
		return "", errors.New("the stats tool returned no text")
	})

	template(tmplMemory, "memory", mimeJSON, "One memory, by its id", func(ctx context.Context, id string) (string, error) {
		if !utf8.ValidString(id) || !memoryIDPattern.MatchString(id) {
			return "", invalidParams("not a memory id")
		}
		mem, err := store.GetByID(ctx, id)
		// An address names one memory: the prefix a tool accepts is not one.
		if errors.Is(err, memory.ErrNotFound) || (err == nil && mem.ID != id) {
			return "", notFound("no memory %s", id)
		}
		if err != nil {
			return "", err
		}
		out := mem.ToDict()
		out["notice"] = fence.Notice
		return dumpJSON(out)
	})

	template(tmplDiary, "diary", mimeMarkdown, fmt.Sprintf("An agent's last %d diary entries", resourceDiary),
		func(ctx context.Context, agent string) (string, error) {
			name, err := resourceName(agent, "agent")
			if err != nil {
				return "", err
			}
			entries, err := store.DiaryRead(ctx, name, resourceDiary, "", 0)
			if err != nil {
				return "", err
			}
			if len(entries) == 0 {
				return "", notFound("no diary of %s", name)
			}
			return resourceBlock("## Diary", entries, memory.PackLine), nil
		})

	template(tmplFacts, "facts", mimeJSON, "What holds now about a subject", func(ctx context.Context, subject string) (string, error) {
		name, err := resourceName(subject, "subject")
		if err != nil {
			return "", err
		}
		found, err := store.FactQuery(ctx, memory.FactQueryOpts{Subject: name})
		if err != nil {
			return "", err
		}
		if len(found.Active) == 0 && len(found.Candidates) == 0 {
			return "", notFound("no facts about %s", name)
		}
		more := len(found.Active) - resourceMaxFacts
		found.Active = found.Active[:min(len(found.Active), resourceMaxFacts)]
		out := found.ToMap(factRecord)
		out["notice"] = fence.Notice
		if more > 0 {
			out["left_out"] = more
		}
		return dumpJSON(out)
	})

	// mcp-go lists whatever is registered, so the mode is applied to the
	// answer. Reading a hidden one is refused by its handler, in words.
	offered := func(name string) bool {
		return capabilities.RefuseSurface(name, store.ReadOnly(), o.profile) == nil
	}
	o.hooks.AddAfterListResources(func(_ context.Context, _ any, _ *mcp.ListResourcesRequest, res *mcp.ListResourcesResult) {
		res.Resources = slices.DeleteFunc(res.Resources, func(r mcp.Resource) bool { return !offered(r.URI) })
	})
	o.hooks.AddAfterListResourceTemplates(func(_ context.Context, _ any, _ *mcp.ListResourceTemplatesRequest, res *mcp.ListResourceTemplatesResult) {
		res.ResourceTemplates = slices.DeleteFunc(res.ResourceTemplates, func(t mcp.ResourceTemplate) bool {
			return t.URITemplate == nil || !offered(t.URITemplate.Raw())
		})
	})
}

// resourceBlock is as many of mems as fit the budget, fenced; it says how many
// did not.
func resourceBlock(header string, mems []memory.Memory, render func(memory.Memory) string) string {
	lines := []string{}
	left := resourceTokenBudget
	for _, m := range mems {
		line := render(m)
		if len(lines) == 0 && memory.EstimateTokens(line) > left {
			line = clip(line, left*4)
		}
		left -= memory.EstimateTokens(line + "\n")
		if left < 0 {
			break
		}
		lines = append(lines, line)
	}
	if len(lines) < len(mems) {
		lines = append(lines, fmt.Sprintf("… %d more", len(mems)-len(lines)))
	}
	return fence.Block(header, strings.Join(lines, "\n"))
}

// clip cuts text to limit characters, the last of them an ellipsis.
func clip(text string, limit int) string {
	runes := []rune(text)
	if len(runes) < limit {
		return text
	}
	return string(runes[:limit-1]) + "…"
}

func oneLine(m memory.Memory) string {
	text := strings.Join(strings.Fields(m.Text), " ")
	if utf8.RuneCountInString(text) > resourceMaxName {
		text = clip(text, resourceMaxName)
	}
	mark := ""
	if trust := memory.TrustOrDefault(m.Trust); trust != memory.TrustTrusted {
		mark = " [" + string(trust) + "]"
	}
	return fmt.Sprintf("- (%s)%s %s", m.Type, mark, text)
}

// unquote undoes the percent-encoding of a URI part; what is not an escape
// stays as it is.
func unquote(part string) string {
	if out, err := url.PathUnescape(part); err == nil {
		return out
	}
	return part
}

func resourceName(value, what string) (string, error) {
	value = strings.TrimSpace(value)
	if n := utf8.RuneCountInString(value); n == 0 || n > resourceMaxName {
		return "", invalidParams("%s must have 1 to %d characters", what, resourceMaxName)
	}
	return value, nil
}

// dumpJSON is the body of a JSON resource: indented, and with text as it was
// stored rather than escaped for HTML.
func dumpJSON(payload any) (string, error) {
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(payload); err != nil {
		return "", err
	}
	return strings.TrimSuffix(out.String(), "\n"), nil
}
