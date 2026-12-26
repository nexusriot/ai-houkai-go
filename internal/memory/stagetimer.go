package memory

import (
	"math"
	"time"
)

// stageTimer records where one recall spent its time. lap charges the time
// since the previous lap (or the start) to a stage, so the stages add up to no
// more than the whole and a stage the recall never reached is absent.
type stageTimer struct {
	from  time.Time
	spent map[string]time.Duration
}

func newStageTimer(start time.Time) *stageTimer { return &stageTimer{from: start} }

func (t *stageTimer) lap(stage string) {
	now := time.Now()
	if t.spent == nil {
		t.spent = map[string]time.Duration{}
	}
	t.spent[stage] += now.Sub(t.from)
	t.from = now
}

// stageStat accumulates one stage over the recalls that went through it.
type stageStat struct {
	count  int
	totalS float64
	maxS   float64
}

// recordStages adds one recall's laps to the per-stage totals.
func (s *MemoryStore) recordStages(t *stageTimer) {
	if len(t.spent) == 0 {
		return
	}
	s.metricMu.Lock()
	defer s.metricMu.Unlock()
	if s.stageLatency == nil {
		s.stageLatency = map[string]*stageStat{}
	}
	for stage, d := range t.spent {
		st := s.stageLatency[stage]
		if st == nil {
			st = &stageStat{}
			s.stageLatency[stage] = st
		}
		sec := d.Seconds()
		st.count++
		st.totalS += sec
		st.maxS = math.Max(st.maxS, sec)
	}
}

// stageMetrics is the "recall_stage_ms" entry of Metrics. A stage is counted
// for the recalls that went through it, so the counts differ.
func (s *MemoryStore) stageMetrics() map[string]any {
	s.metricMu.Lock()
	defer s.metricMu.Unlock()
	out := make(map[string]any, len(s.stageLatency))
	for stage, st := range s.stageLatency {
		out[stage] = map[string]any{
			"count": st.count,
			"sum":   roundMs(st.totalS),
			"avg":   roundMs(st.totalS / float64(st.count)),
			"max":   roundMs(st.maxS),
		}
	}
	return out
}

// roundMs is seconds as milliseconds, to the microsecond.
func roundMs(seconds float64) float64 { return math.Round(seconds*1e3*1e3) / 1e3 }
