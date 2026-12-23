package maintenance

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/spool"
)

func TestTickFilesTheHookQueue(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	store := newStore(t)
	cfg := store.Config()
	job := spool.CheckpointPayload{Agent: "claude-code", Entry: "from a hook", IdempotencyKey: "k"}
	if _, err := spool.Enqueue(cfg.Path, cfg.Collection, spool.KindCheckpoint, job, ""); err != nil {
		t.Fatal(err)
	}
	res := Tick(context.Background(), store, store, Config{DecayEvery: -1, ReflectEvery: -1, PurgeEvery: -1},
		filepath.Join(t.TempDir(), "state.json"), nowSec())
	if res.Err != nil || res.SpoolErr != nil || res.SpoolProcessed != 1 {
		t.Errorf("tick = %+v", res)
	}
}

func TestTickLinksOnlyWhenAsked(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, apply := range []bool{false, true} {
		store := newStore(t)
		ctx := context.Background()
		for _, text := range []string{"Packeta delivers in Prague", "Packeta charges in Prague", "lunch is at noon"} {
			o := memory.RememberOpts{}
			if text != "lunch is at noon" {
				o.Entities = []string{"Packeta", "Prague"}
			}
			if _, _, _, err := store.Remember(ctx, text, o); err != nil {
				t.Fatal(err)
			}
		}
		res := Tick(ctx, store, store, Config{AutolinkApply: apply, Reflect: true, DecayEvery: -1, PurgeEvery: -1},
			filepath.Join(t.TempDir(), "state.json"), nowSec())
		if res.AutolinkErr != nil || (res.Autolinked > 0) != apply {
			t.Errorf("apply=%v: tick = %+v", apply, res)
		}
	}
}
