package mcpserver

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
)

// The handlers read an argument of another type than the declared one as if it
// was not given. For a filter that widens the answer; for `older_than_days` or
// `dry_run` it destroys data. So arguments are checked against the tool's own
// schema first: what has one clear reading ("30" for 30) is converted, the
// rest is refused.

// checkArgs returns args in the declared types. A null is an absent argument.
func checkArgs(tool mcp.Tool, args map[string]any) (map[string]any, error) {
	return checkProps(tool.InputSchema.Properties, args, "")
}

func checkProps(props map[string]any, args map[string]any, prefix string) (map[string]any, error) {
	out := make(map[string]any, len(args))
	for name, v := range args {
		if v == nil {
			continue
		}
		if prop, ok := props[name].(map[string]any); ok {
			var err error
			if v, err = checkArg(prop, v); err != nil {
				return nil, fmt.Errorf("%s%s %w", prefix, name, err)
			}
		}
		out[name] = v
	}
	return out, nil
}

func checkArg(prop map[string]any, v any) (any, error) {
	switch prop["type"] {
	case "string":
		switch x := v.(type) {
		case string:
			return x, nil
		case float64: // a timestamp where a span like "7d" is also allowed
			return strconv.FormatFloat(x, 'f', -1, 64), nil
		}
		return nil, fmt.Errorf("must be a string, got %s", jsonOf(v))
	case "number", "integer":
		f, ok := v.(float64)
		if s, isText := v.(string); isText {
			n, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
			f, ok = n, err == nil
		}
		if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("must be a number, got %s", jsonOf(v))
		}
		return f, nil
	case "boolean":
		switch v {
		case true, "true":
			return true, nil
		case false, "false":
			return false, nil
		}
		return nil, fmt.Errorf("must be true or false, got %s", jsonOf(v))
	case "array":
		list, ok := v.([]any)
		if s, isText := v.(string); isText {
			ok = json.Unmarshal([]byte(s), &list) == nil && list != nil
		}
		if !ok {
			return nil, fmt.Errorf("must be an array, got %s", jsonOf(v))
		}
		if items, _ := prop["items"].(map[string]any); items["type"] == "string" {
			for _, x := range list {
				if _, ok := x.(string); !ok {
					return nil, fmt.Errorf("must hold only strings, got %s", jsonOf(x))
				}
			}
		}
		return list, nil
	case "object":
		m, ok := v.(map[string]any)
		if s, isText := v.(string); isText {
			ok = json.Unmarshal([]byte(s), &m) == nil && m != nil
		}
		if !ok {
			return nil, fmt.Errorf("must be an object, got %s", jsonOf(v))
		}
		return m, nil
	}
	return v, nil
}

func jsonOf(v any) string {
	b, _ := json.Marshal(v)
	if r := []rune(string(b)); len(r) > 60 {
		return string(r[:60]) + "…"
	}
	return string(b)
}
