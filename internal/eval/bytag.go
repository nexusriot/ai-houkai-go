package eval

import (
	"errors"
	"math"
	"slices"
	"sort"
)

// TagMetrics are the scores over the cases carrying one tag. A nil value was
// not computable: the ranking metrics when every such case expects an empty
// answer, NoResultAccuracy when none does.
type TagMetrics struct {
	N                int      `json:"n"`
	HitRateAtK       *float64 `json:"hit_rate_at_k"`
	RecallAtK        *float64 `json:"recall_at_k"`
	MRR              *float64 `json:"mrr"`
	NDCGAtK          *float64 `json:"ndcg_at_k"`
	NoResultAccuracy *float64 `json:"no_result_accuracy"`
}

// Metrics returns the scores by name, so a tag is held to a baseline the way
// a whole run is.
func (m TagMetrics) Metrics() Metrics {
	return Metrics{
		"hit_rate_at_k": m.HitRateAtK, "recall_at_k": m.RecallAtK, "mrr": m.MRR,
		"ndcg_at_k": m.NDCGAtK, "no_result_accuracy": m.NoResultAccuracy,
	}
}

// Tags lists every tag the cases carry, sorted: the order a per-tag report
// uses when none is asked for.
func Tags(cases []Case) []string {
	seen := map[string]bool{}
	for _, c := range cases {
		for _, t := range c.Tags {
			seen[t] = true
		}
	}
	out := make([]string, 0, len(seen))
	for t := range seen {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// MetricsByTag returns the metrics of result over the cases carrying each tag.
//
// One overall figure hides which kind of question a ranking is bad at; a gold
// set that tags its cases by kind (an exact identifier, an answer one link
// away, the newest of several) shows it. result must come from Evaluate over
// these same cases. tags limits the report; nil means every tag in the set.
func MetricsByTag(cases []Case, result Result, tags []string) (map[string]TagMetrics, error) {
	if len(cases) != len(result.PerCase) {
		return nil, errors.New("the result is not of these cases")
	}
	if tags == nil {
		tags = Tags(cases)
	}
	round := func(sum float64, n int) *float64 {
		if n == 0 {
			return nil
		}
		v := math.Round(sum/float64(n)*1e6) / 1e6
		return &v
	}
	out := make(map[string]TagMetrics, len(tags))
	for _, tag := range tags {
		var hit, recall, rr, ndcg, emptyOK float64
		var n, ranked, empty int
		for i, c := range cases {
			if !slices.Contains(c.Tags, tag) {
				continue
			}
			n++
			m := result.PerCase[i]
			if c.ExpectNoResults {
				empty++
				if m.Correct {
					emptyOK++
				}
				continue
			}
			ranked++
			if RecallAtK(m.Retrieved, c.Relevant(), m.K) > 0 {
				hit++
			}
			recall += m.RecallAtK
			rr += m.RR
			ndcg += m.NDCGAtK
		}
		out[tag] = TagMetrics{
			N: n, HitRateAtK: round(hit, ranked), RecallAtK: round(recall, ranked),
			MRR: round(rr, ranked), NDCGAtK: round(ndcg, ranked),
			NoResultAccuracy: round(emptyOK, empty),
		}
	}
	return out, nil
}
