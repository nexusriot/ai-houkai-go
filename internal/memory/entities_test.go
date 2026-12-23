package memory

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/entities"
)

func TestEntitiesFollowEditsMergesAndArchives(t *testing.T) {
	s, ctx := srcAuto(t), context.Background()
	remember := func(text string) Memory {
		m, _, _, err := s.Remember(ctx, text, RememberOpts{})
		srcOK(t, err)
		return m
	}
	m := remember("we picked Kestrel")
	for _, step := range []struct {
		o    EditOpts
		want []string
	}{
		{EditOpts{Text: srcPtr("we picked Falcon")}, []string{"Falcon"}},
		{EditOpts{Tags: []string{"t"}}, []string{"Falcon"}},
		{EditOpts{Entities: []string{"Mine"}}, []string{"Mine"}},
	} {
		got, err := s.Edit(ctx, m.ID, step.o)
		srcOK(t, err)
		srcEq(t, "entities", got.Entities, step.want)
	}
	a, b := remember("we use Kestrel"), remember("we use Falcon")
	merged, err := s.Merge(ctx, a.ID, b.ID, "")
	srcOK(t, err)
	srcEq(t, "merged", merged.Entities, []string{"Falcon", "Kestrel"})

	archive := filepath.Join(t.TempDir(), "x.ahkai")
	_, err = s.Export(ctx, archive, ExportOpts{IncludeVectors: true})
	srcOK(t, err)
	other := srcNew(t)
	_, err = other.Import(ctx, archive, ImportOpts{})
	srcOK(t, err)
	got, err := other.GetByID(ctx, merged.ID)
	srcOK(t, err)
	srcEq(t, "imported", got.Entities, merged.Entities)
}

func TestBackfillEntities(t *testing.T) {
	s, ctx := srcNew(t), context.Background()
	m, _, _, err := s.Remember(ctx, "we run Kestrel in Frankfurt", RememberOpts{})
	srcOK(t, err)
	_, _, _, err = s.Remember(ctx, "nothing here", RememberOpts{})
	srcOK(t, err)
	s.embedder = failEmbedder{} // it must not embed
	for _, apply := range []bool{false, true} {
		res, err := s.BackfillEntities(ctx, apply)
		srcOK(t, err)
		srcEq(t, "memories", res.Memories, 1)
		got, err := s.GetByID(ctx, m.ID)
		srcOK(t, err)
		want := []string{}
		if apply {
			want = []string{"Frankfurt", "Kestrel"}
		}
		srcEq(t, "entities", got.Entities, want)
	}
	res, err := s.BackfillEntities(ctx, false)
	srcOK(t, err)
	srcEq(t, "left", res.Memories, 0)
}

func TestTheEntityRegistryIsFollowed(t *testing.T) {
	s, ctx := srcAuto(t), context.Background()
	r := &entities.Registry{People: map[string]any{"ana": map[string]any{}},
		Aliases: map[string]string{"bird": "Kestrel"}, Blocked: []string{"Hetzner"}}
	srcOK(t, r.Save(EntityRegistryPath(s.Config().Path, s.Config().Collection)))
	m, _, _, err := s.Remember(ctx, "ana moved bird to Hetzner", RememberOpts{})
	srcOK(t, err)
	srcEq(t, "entities", m.Entities, []string{"ana", "Kestrel"})
	hits, err := s.Recall(ctx, "x", 5, RecallOpts{Entity: "BIRD"})
	srcOK(t, err)
	srcEq(t, "hits", len(hits), 1)
}
