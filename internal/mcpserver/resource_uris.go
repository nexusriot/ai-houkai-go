package mcpserver

import (
	"fmt"
	"slices"
	"strings"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

// diarySource starts the source of a diary entry; the agent's name follows.
const diarySource = "diary:"

// fixedResources are the resources every change of unknown extent touches.
var fixedResources = []string{uriPinned, uriRecent, uriStats, uriWakeup}

// resourceURI is the address of one templated resource, "" for a name that
// cannot have one.
func resourceURI(kind string, name any) string {
	text, ok := name.(string)
	if !ok || strings.TrimSpace(text) == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString(resourceScheme + kind + "/")
	for _, c := range []byte(text) {
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9',
			c == '_', c == '.', c == '-', c == '~':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// urisFor lists, sorted, the resources a change of the change feed touches:
// what a subscribed client would have to read again. The states are looked at
// when the change carries them (MemoryStore.Changes with include "full").
func urisFor(c memory.Change) []string {
	if c.Kind == memory.ChangeReset {
		return slices.Clone(fixedResources)
	}
	if !slices.Contains([]string{memory.ChangeUpsert, memory.ChangeDelete, memory.ChangeLink}, c.Kind) {
		return nil
	}
	found := map[string]bool{uriStats: true}
	if c.ID != "*" {
		found[resourceURI("memory", c.ID)] = true
	}
	if c.Kind != memory.ChangeLink {
		found[uriRecent], found[uriWakeup] = true, true
		for _, row := range []map[string]any{c.Before, c.After} {
			if pinned, _ := row["pinned"].(bool); pinned {
				found[uriPinned] = true
			}
			if source, _ := row["source"].(string); strings.HasPrefix(source, diarySource) {
				found[resourceURI("diary", source[len(diarySource):])] = true
			}
			found[resourceURI("facts", row["fact_subject"])] = true
		}
	}
	delete(found, "")
	out := make([]string, 0, len(found))
	for uri := range found {
		out = append(out, uri)
	}
	slices.Sort(out)
	return out
}
