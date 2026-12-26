package decay

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func TestDecayListensToFeedbackWhenToldTo(t *testing.T) {
	at := ts(0)
	good := memory.Memory{ID: "good", Importance: 0.5, LastAccessed: at, FbPos: 1, FbAt: at}
	plain := memory.Memory{ID: "plain", Importance: 0.5, LastAccessed: at}
	// Ten "wrong" signals: the cap's worth against it.
	bad := memory.Memory{ID: "bad", Importance: 0.5, LastAccessed: at, FbNeg: memory.FeedbackEvidenceCap, FbAt: at}
	now := time.Now()

	off := New(nil, 0.1, 0.05, nil, 0)
	if g, b := off.scoreAt(good, now), off.scoreAt(bad, now); g != b {
		t.Errorf("feedback counted with the weight off: %v, %v", g, b)
	}
	on := New(nil, 0.1, 0.05, nil, 0)
	on.UtilityWeight = 1
	g, p, b := on.scoreAt(good, now), on.scoreAt(plain, now), on.scoreAt(bad, now)
	if !(g > p && p > b) {
		t.Errorf("good %v, plain %v, bad %v", g, p, b)
	}
	if p != off.scoreAt(plain, now) {
		t.Errorf("an unrated memory scores %v with the weight, %v without", p, off.scoreAt(plain, now))
	}
	// Never by less than a tenth, however bad.
	if want := 0.1 * off.scoreAt(bad, now); math.Abs(float64(b-want)) > 1e-6 {
		t.Errorf("bad = %v, want %v", b, want)
	}
}

func TestPruneTakesFeedbackIntoAccount(t *testing.T) {
	mems := func() []memory.Memory {
		return []memory.Memory{
			{ID: "plain", Type: memory.Semantic, Importance: 0.3, LastAccessed: ts(10)},
			{ID: "wrong", Type: memory.Semantic, Importance: 0.3, LastAccessed: ts(10),
				FbNeg: memory.FeedbackEvidenceCap, FbAt: ts(0)},
		}
	}
	deaf := New(&fakeStore{mems: mems()}, 0.1, 0.05, nil, 0)
	if pruned, err := deaf.Prune(context.Background(), true); err != nil || len(pruned) != 0 {
		t.Fatalf("without the weight: %v, %v", pruned, err)
	}
	listening := New(&fakeStore{mems: mems()}, 0.1, 0.05, nil, 0)
	listening.UtilityWeight = 1
	pruned, err := listening.Prune(context.Background(), true)
	if err != nil || len(pruned) != 1 || pruned[0].ID != "wrong" {
		t.Fatalf("with the weight: %v, %v", pruned, err)
	}
}
