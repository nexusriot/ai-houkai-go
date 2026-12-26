package memory

import "context"

// SubgraphDirected is Subgraph following links as drawn ("out"), against
// their direction ("in"), or both ways. Edges are always given as drawn.
func (s *MemoryStore) SubgraphDirected(ctx context.Context, ids []string, depth int, direction string) (Graph, error) {
	var g Graph
	if err := validateChoice(direction, Directions, "direction"); err != nil {
		return g, err
	}
	var in *incomingLinks
	if direction != "out" && depth > 0 {
		var err error
		if in, err = s.incoming(ctx); err != nil {
			return g, err
		}
	}
	type step struct {
		from, to, rel string // the edge, as drawn
		other         string // what is at its other end
	}
	// edgesAt is each edge to follow from m.
	edgesAt := func(m Memory) ([]step, error) {
		var out []step
		if direction != "in" {
			for _, l := range m.Links {
				out = append(out, step{m.ID, l.To, l.Rel, l.To})
			}
		}
		if in != nil {
			from, err := in.of(ctx, m.ID, &m)
			if err != nil {
				return nil, err
			}
			for _, e := range from {
				out = append(out, step{e.Src, m.ID, e.Rel, e.Src})
			}
		}
		return out, nil
	}

	// Everything within reach, one read per hop; the walk below only decides
	// what of it belongs to the graph.
	rows, level := map[string]Memory{}, ids
	edges := map[string][]step{}
	for d := 0; d <= depth && len(level) > 0; d++ {
		known := len(rows)
		if err := s.load(ctx, rows, level); err != nil {
			return g, err
		}
		if d == 0 {
			for _, id := range ids {
				if _, ok := rows[id]; !ok {
					if m, err := s.GetByID(ctx, id); err == nil { // a prefix
						rows[id], rows[m.ID] = m, m
					}
				}
			}
		}
		if len(rows) == known {
			break
		}
		var next []string
		for _, id := range level {
			m, ok := rows[id]
			if !ok {
				continue
			}
			if _, done := edges[m.ID]; !done {
				found, err := edgesAt(m)
				if err != nil {
					return g, err
				}
				edges[m.ID] = found
			}
			for _, e := range edges[m.ID] {
				if _, ok := rows[e.other]; !ok {
					next = append(next, e.other)
				}
			}
		}
		level = next
	}

	// Best remaining budget seen per node: a plain visited set would truncate
	// diamonds, where a node first reached with no hops left is reached again
	// by a shorter path with hops to spare.
	bestRemaining := map[string]int{}
	inNodes := map[string]bool{}
	edgeSeen := map[[3]string]bool{}
	var visit func(mid string, remaining int) error
	visit = func(mid string, remaining int) error {
		m, ok := rows[mid]
		if !ok {
			return nil
		}
		if prev, ok := bestRemaining[m.ID]; ok && prev >= remaining {
			return nil
		}
		bestRemaining[m.ID] = remaining
		if !inNodes[m.ID] {
			inNodes[m.ID] = true
			g.Nodes = append(g.Nodes, m)
		}
		if remaining <= 0 {
			return nil
		}
		found, done := edges[m.ID]
		if !done {
			var err error
			if found, err = edgesAt(m); err != nil {
				return err
			}
			edges[m.ID] = found
		}
		for _, e := range found {
			if k := [3]string{e.from, e.to, e.rel}; !edgeSeen[k] {
				edgeSeen[k] = true
				g.Edges = append(g.Edges, struct {
					From string
					To   string
					Rel  string
				}{From: e.from, To: e.to, Rel: e.rel})
			}
			if err := visit(e.other, remaining-1); err != nil {
				return err
			}
		}
		return nil
	}
	for _, mid := range ids {
		if err := visit(mid, depth); err != nil {
			return g, err
		}
	}
	return g, nil
}
