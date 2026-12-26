package audit

import (
	"context"
	"fmt"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

// linkIndexChecks says whether asking what points at a memory reads every
// row: for the whole collection, or for the rows too widely linked to list.
func linkIndexChecks(ctx context.Context, store *memory.MemoryStore, mems []memory.Memory) ([]Check, error) {
	status, err := store.LinksStatus(ctx)
	if err != nil {
		return nil, err
	}
	used := false
	var wide []string
	for _, m := range mems {
		used = used || len(m.Links) > 0
		if m.InboundOverflow() {
			wide = append(wide, fmt.Sprintf("%s: more than %d incoming links", short(m.ID), memory.InboundCap))
		}
	}
	index := check("link_index", nil, "", true)
	if indexed, _ := status["indexed"].(bool); !indexed {
		index = check("link_index", []string{"incoming links are found by reading every memory"},
			"houkai links reindex", used)
	}
	return []Check{index,
		check("widely_linked", wide, "nothing to fix: these are answered by reading every memory", used)}, nil
}
