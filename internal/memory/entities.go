package memory

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"sort"

	"github.com/nexusriot/ai-houkai-go/internal/entities"
	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
)

// EntityRegistryPath is where a collection's registry of names lives.
func EntityRegistryPath(storePath, collection string) string {
	return filepath.Join(sidecar.StoreParent(storePath),
		entities.RegistryFile(sidecar.StoreKey(storePath, collection)))
}

// EntityRegistry is the user's entity registry, re-read when its file changes.
func (s *MemoryStore) EntityRegistry() *entities.Registry {
	path := EntityRegistryPath(s.cfg.Path, s.cfg.Collection)
	s.registryMu.Lock()
	defer s.registryMu.Unlock()
	st, err := os.Stat(path)
	if err != nil {
		return &entities.Registry{}
	}
	stamp := st.ModTime().UnixNano()
	if s.registry == nil || s.registryStamp != stamp {
		loaded, err := entities.LoadRegistry(path)
		if err != nil {
			log.Printf("ai-houkai: entity registry ignored: %v", err)
			loaded = &entities.Registry{}
		}
		s.registry, s.registryStamp = loaded, stamp
	}
	return s.registry
}

func checkEntities(names []string) ([]string, error) {
	out, err := entities.Check(names)
	if err != nil {
		return nil, validationErrorf("%s", err)
	}
	if out == nil {
		out = []string{}
	}
	return out, nil
}

// extracts reports whether stored texts have their names extracted.
func (s *MemoryStore) extracts() bool { return s.cfg.AutoEntities || s.cfg.EntityFn != nil }

func (s *MemoryStore) namesIn(text string) ([]string, error) {
	if s.cfg.EntityFn != nil {
		return checkEntities(s.cfg.EntityFn(text))
	}
	return entities.Extract(text, s.EntityRegistry()), nil
}

func (s *MemoryStore) storedEntities(text string) ([]string, error) {
	if !s.extracts() {
		return []string{}, nil
	}
	names, err := s.namesIn(text)
	if names == nil {
		names = []string{}
	}
	return names, err
}

// mentions reports whether m is recorded as being about the entity with key.
func mentions(m Memory, key string) bool {
	for _, e := range m.Entities {
		if entities.Key(e) == key {
			return true
		}
	}
	return false
}

// entityOverlap is, per memory, how much of the query's names it mentions;
// nil when the query names nothing the pool mentions.
func (s *MemoryStore) entityOverlap(query string, mems []Memory) []entities.Overlap {
	wanted, err := s.namesIn(query)
	if err != nil || len(wanted) == 0 || len(mems) == 0 {
		return nil
	}
	pool := make([][]string, len(mems))
	for i, m := range mems {
		pool[i] = m.Entities
	}
	overlap := entities.IDFOverlap(wanted, pool)
	for _, o := range overlap {
		if o.Share > 0 {
			return overlap
		}
	}
	return nil
}

// NameCount is an entity and the number of memories naming it.
type NameCount struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// BackfillResult reports BackfillEntities.
type BackfillResult struct {
	Memories int         `json:"memories"`
	Applied  bool        `json:"applied"`
	Top      []NameCount `json:"top"`
}

// BackfillEntities records entities on memories that have none, without
// re-embedding. Nothing is written unless apply.
func (s *MemoryStore) BackfillEntities(ctx context.Context, apply bool) (BackfillResult, error) {
	out := BackfillResult{Applied: apply, Top: []NameCount{}}
	mems, err := s.allMemories(ctx)
	if err != nil {
		return out, err
	}
	var changes []change
	counts := map[string]int{}
	for _, m := range mems {
		if len(m.Entities) > 0 {
			continue
		}
		names, err := s.namesIn(m.Text)
		if err != nil {
			return out, err
		}
		if len(names) == 0 {
			continue
		}
		before := m.ToDict()
		m.Entities = names
		changes = append(changes, change{before: before, mem: m})
		for _, n := range names {
			counts[n]++
		}
	}
	out.Memories = len(changes)
	for n, c := range counts {
		out.Top = append(out.Top, NameCount{n, c})
	}
	sort.Slice(out.Top, func(i, j int) bool {
		if out.Top[i].Count != out.Top[j].Count {
			return out.Top[i].Count > out.Top[j].Count
		}
		return out.Top[i].Name < out.Top[j].Name
	})
	if len(out.Top) > 20 {
		out.Top = out.Top[:20]
	}
	if !apply {
		return out, nil
	}
	defer s.AsActor("entities")()
	return out, s.saveEdits(ctx, changes)
}
