// Package eval scores retrieval quality against a gold set.
//
// A port of Python's ai_houkai/eval.py, metric-for-metric, so the two ports
// report the same numbers for the same store and gold set. Dependency-free,
// matching the project's local-first philosophy.
//
// The metric functions also work standalone on any ranked list of ids:
//
//	RecallAtK([]string{"a", "b", "c"}, []string{"b"}, 2)  // -> 1.0
package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"time"
)

// MaxGrade is the highest relevance a judgment may give an id.
const MaxGrade = 3

// Recaller is the subset of MemoryStore that Evaluate needs. Keeping it an
// interface lets tests score a canned ranking without a live store.
type Recaller interface {
	Recall(ctx context.Context, query string, k int, opts RecallOpts) ([]Hit, error)
}

// RecallOpts and Hit mirror the store's shapes without importing it, so the
// eval package stays a leaf (memory imports nothing from here).
type RecallOpts struct {
	Mode           string
	Fusion         string
	Graph          *float32
	Diversity      *float32
	DedupThreshold *float32
	MinCosine      *float32
	ExpandRerank   bool
	// Entity is the shared-name weight (hybrid only).
	Entity *float32
	// Utility is the feedback weight (hybrid only).
	Utility *float32
	// Type, Tag and Source filter the recalled memories.
	Type   string
	Tag    string
	Source string
}

// Hit is one ranked result; only the id matters for ranking metrics.
type Hit struct {
	ID string
}

// RecallAtK is the fraction of relevant ids appearing in the top k.
// Counts distinct matches so a duplicated retrieved id cannot exceed 1.0.
func RecallAtK(retrieved []string, relevant []string, k int) float64 {
	rel := toSet(relevant)
	if len(rel) == 0 {
		return 0
	}
	top := toSet(head(retrieved, k))
	hits := 0
	for id := range top {
		if rel[id] {
			hits++
		}
	}
	return float64(hits) / float64(len(rel))
}

// PrecisionAtK is the fraction of the top k that is relevant.
func PrecisionAtK(retrieved []string, relevant []string, k int) float64 {
	rel := toSet(relevant)
	top := head(retrieved, k)
	if len(top) == 0 {
		return 0
	}
	hits := 0
	for _, id := range top {
		if rel[id] {
			hits++
		}
	}
	return float64(hits) / float64(len(top))
}

// ReciprocalRank is 1/rank of the first relevant id (0 if none retrieved).
func ReciprocalRank(retrieved []string, relevant []string) float64 {
	rel := toSet(relevant)
	for i, id := range retrieved {
		if rel[id] {
			return 1.0 / float64(i+1)
		}
	}
	return 0
}

// AveragePrecision credits each relevant id once, at its first occurrence.
func AveragePrecision(retrieved []string, relevant []string) float64 {
	rel := toSet(relevant)
	if len(rel) == 0 {
		return 0
	}
	seen := map[string]bool{}
	hits := 0
	total := 0.0
	for i, id := range retrieved {
		if rel[id] && !seen[id] {
			seen[id] = true
			hits++
			total += float64(hits) / float64(i+1)
		}
	}
	return total / float64(len(rel))
}

// DCGAtK is discounted cumulative gain (binary relevance) over the top k.
// A relevant id is credited once so duplicates cannot inflate the gain.
func DCGAtK(retrieved []string, relevant []string, k int) float64 {
	rel := toSet(relevant)
	seen := map[string]bool{}
	total := 0.0
	for i, id := range head(retrieved, k) {
		if rel[id] && !seen[id] {
			seen[id] = true
			total += 1.0 / math.Log2(float64(i+2))
		}
	}
	return total
}

// NDCGAtK is normalised DCG@k (binary relevance) in [0, 1].
func NDCGAtK(retrieved []string, relevant []string, k int) float64 {
	rel := toSet(relevant)
	if len(rel) == 0 {
		return 0
	}
	ideal := len(rel)
	if k < ideal {
		ideal = k
	}
	idcg := 0.0
	for i := 1; i <= ideal; i++ {
		idcg += 1.0 / math.Log2(float64(i+1))
	}
	if idcg == 0 {
		return 0
	}
	return DCGAtK(retrieved, relevant, k) / idcg
}

// GradedNDCGAtK is normalised DCG@k with graded relevance (gain 2^grade - 1),
// in [0, 1]. With every grade equal to 1 it is exactly NDCGAtK.
func GradedNDCGAtK(retrieved []string, judgments map[string]int, k int) float64 {
	gain := func(grade, rank int) float64 {
		return (math.Exp2(float64(grade)) - 1) / math.Log2(float64(rank+1))
	}
	seen := map[string]bool{}
	dcg := 0.0
	for i, id := range head(retrieved, k) {
		if !seen[id] {
			seen[id] = true
			dcg += gain(judgments[id], i+1)
		}
	}
	grades := make([]int, 0, len(judgments))
	for _, g := range judgments {
		grades = append(grades, g)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(grades)))
	idcg := 0.0
	for i, g := range grades {
		if i >= k {
			break
		}
		idcg += gain(g, i+1)
	}
	if idcg == 0 {
		return 0
	}
	return dcg / idcg
}

// Case is one query and what the right answer to it is: RelevantIDs (binary
// relevance), Judgments (graded 0..MaxGrade; 1 or higher counts as relevant),
// Spans (binary relevance, named by source and text; Resolve turns them into
// RelevantIDs), or ExpectNoResults (the correct answer is an empty list).
//
// K and Mode are zero / empty by default so they fall back to Evaluate's
// defaults; set them per case only to override. The filters below them win
// over the run's own.
type Case struct {
	Query           string         `json:"query"`
	RelevantIDs     []string       `json:"relevant_ids,omitempty"`
	K               int            `json:"k,omitempty"`
	Mode            string         `json:"mode,omitempty"`
	Judgments       map[string]int `json:"judgments,omitempty"`
	ExpectNoResults bool           `json:"expect_no_results,omitempty"`
	Tags            []string       `json:"tags,omitempty"`
	Spans           []Span         `json:"spans,omitempty"`

	MinCosine *float32 `json:"min_cosine,omitempty"`
	Type      string   `json:"type,omitempty"`
	Tag       string   `json:"tag,omitempty"`
	Source    string   `json:"source,omitempty"`
}

// Relevant returns the ids that count as relevant for the binary metrics.
func (c Case) Relevant() []string {
	if c.Judgments == nil {
		return c.RelevantIDs
	}
	ids := make([]string, 0, len(c.Judgments))
	for id, grade := range c.Judgments {
		if grade >= 1 {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids
}

// recallOpts overlays the case's own filters on the run's options.
func (c Case) recallOpts(run RecallOpts, mode string) RecallOpts {
	run.Mode = mode
	if c.MinCosine != nil {
		run.MinCosine = c.MinCosine
	}
	if c.Type != "" {
		run.Type = c.Type
	}
	if c.Tag != "" {
		run.Tag = c.Tag
	}
	if c.Source != "" {
		run.Source = c.Source
	}
	return run
}

// CaseResult is the per-case breakdown. A case that expects no results has
// only a verdict (Correct); its ranking metrics are meaningless and stay zero.
type CaseResult struct {
	Query        string   `json:"query"`
	K            int      `json:"k"`
	RecallAtK    float64  `json:"recall_at_k"`
	PrecisionAtK float64  `json:"precision_at_k"`
	RR           float64  `json:"rr"`
	AP           float64  `json:"ap"`
	NDCGAtK      float64  `json:"ndcg_at_k"`
	Retrieved    []string `json:"retrieved"`

	ExpectNoResults bool `json:"-"`
	Correct         bool `json:"-"`
}

// MarshalJSON leaves the ranking metrics out of an empty-answer case, where a
// zero would read as a failed ranking.
func (r CaseResult) MarshalJSON() ([]byte, error) {
	if !r.ExpectNoResults {
		type plain CaseResult
		return json.Marshal(plain(r))
	}
	return json.Marshal(struct {
		Query           string   `json:"query"`
		K               int      `json:"k"`
		ExpectNoResults bool     `json:"expect_no_results"`
		Correct         bool     `json:"correct"`
		Retrieved       []string `json:"retrieved"`
	}{r.Query, r.K, true, r.Correct, r.Retrieved})
}

// Result is the aggregate over all cases. K is -1 when the cases used mixed k.
type Result struct {
	N            int          `json:"n"`
	K            int          `json:"k"`
	RecallAtK    float64      `json:"recall_at_k"`
	PrecisionAtK float64      `json:"precision_at_k"`
	MRR          float64      `json:"mrr"`
	MAP          float64      `json:"map"`
	NDCGAtK      float64      `json:"ndcg_at_k"`
	PerCase      []CaseResult `json:"per_case"`

	// HitRateAtK is the share of ranked cases with a relevant hit in the top k.
	HitRateAtK float64 `json:"hit_rate_at_k"`
	// NoResultAccuracy is nil when no case expects an empty answer.
	NoResultAccuracy *float64 `json:"no_result_accuracy"`
	// LatencyMS holds the p50 and p95 recall latency; empty without cases.
	LatencyMS map[string]float64 `json:"latency_ms"`
}

// Metrics returns the scores alone, rounded: what a baseline file stores.
func (r Result) Metrics() Metrics {
	round := func(v float64) *float64 {
		v = math.Round(v*1e6) / 1e6
		return &v
	}
	m := Metrics{
		"recall_at_k":        round(r.RecallAtK),
		"precision_at_k":     round(r.PrecisionAtK),
		"mrr":                round(r.MRR),
		"map":                round(r.MAP),
		"ndcg_at_k":          round(r.NDCGAtK),
		"hit_rate_at_k":      round(r.HitRateAtK),
		"no_result_accuracy": nil,
	}
	if r.NoResultAccuracy != nil {
		m["no_result_accuracy"] = round(*r.NoResultAccuracy)
	}
	return m
}

// Rounded returns the result with its averages rounded to places decimals.
func (r Result) Rounded(places int) Result {
	scale := math.Pow(10, float64(places))
	for _, v := range []*float64{&r.RecallAtK, &r.PrecisionAtK, &r.MRR, &r.MAP, &r.NDCGAtK, &r.HitRateAtK} {
		*v = math.Round(*v*scale) / scale
	}
	return r
}

// Options configures a run.
type Options struct {
	DefaultK    int    // default 5
	DefaultMode string // default "hybrid"
	Recall      RecallOpts
}

// Evaluate runs each case through the store and aggregates ranking metrics.
//
// Recall is invoked read-only (the caller's RecallOpts are forwarded with
// touch disabled by the adapter) so evaluating does not perturb access-count
// or recency.
//
// Cases expecting an empty answer are scored only by NoResultAccuracy; the
// ranking metrics average over the others.
func Evaluate(ctx context.Context, store Recaller, cases []Case, opts Options) (Result, error) {
	if opts.DefaultK == 0 {
		opts.DefaultK = 5
	}
	if opts.DefaultMode == "" {
		opts.DefaultMode = "hybrid"
	}

	var sumRecall, sumPrecision, sumRR, sumAP, sumNDCG float64
	var ranked, hit, empty, emptyOK int
	latencies := make([]float64, 0, len(cases))
	perCase := make([]CaseResult, 0, len(cases))
	ksUsed := map[int]bool{}

	for _, c := range cases {
		k := c.K
		if k == 0 {
			k = opts.DefaultK
		}
		mode := c.Mode
		if mode == "" {
			mode = opts.DefaultMode
		}
		ksUsed[k] = true
		if len(c.Spans) > 0 && len(c.RelevantIDs) == 0 {
			// Scored as it stands, the case would be a zero nobody asked for.
			return Result{}, fmt.Errorf("case '%s': its spans were not resolved against a store", c.Query)
		}

		started := time.Now()
		hits, err := store.Recall(ctx, c.Query, k, c.recallOpts(opts.Recall, mode))
		if err != nil {
			return Result{}, err
		}
		latencies = append(latencies, float64(time.Since(started))/float64(time.Millisecond))
		ids := make([]string, len(hits))
		for i, h := range hits {
			ids[i] = h.ID
		}

		if c.ExpectNoResults {
			empty++
			if len(ids) == 0 {
				emptyOK++
			}
			perCase = append(perCase, CaseResult{Query: c.Query, K: k,
				ExpectNoResults: true, Correct: len(ids) == 0, Retrieved: ids})
			continue
		}
		ranked++
		relevant := c.Relevant()
		ndcg := 0.0
		if c.Judgments != nil {
			ndcg = GradedNDCGAtK(ids, c.Judgments, k)
		} else {
			ndcg = NDCGAtK(ids, relevant, k)
		}
		cr := CaseResult{
			Query:        c.Query,
			K:            k,
			RecallAtK:    RecallAtK(ids, relevant, k),
			PrecisionAtK: PrecisionAtK(ids, relevant, k),
			RR:           ReciprocalRank(ids, relevant),
			AP:           AveragePrecision(ids, relevant),
			NDCGAtK:      ndcg,
			Retrieved:    ids,
		}
		perCase = append(perCase, cr)
		if cr.RecallAtK > 0 {
			hit++
		}
		sumRecall += cr.RecallAtK
		sumPrecision += cr.PrecisionAtK
		sumRR += cr.RR
		sumAP += cr.AP
		sumNDCG += cr.NDCGAtK
	}

	denom := float64(ranked)
	if ranked == 0 {
		denom = 1
	}
	var noResultAccuracy *float64
	if empty > 0 {
		v := float64(emptyOK) / float64(empty)
		noResultAccuracy = &v
	}
	// Label the result with the k actually used when uniform, else -1 ("mixed").
	resultK := -1
	if len(ksUsed) == 1 {
		keys := make([]int, 0, 1)
		for k := range ksUsed {
			keys = append(keys, k)
		}
		sort.Ints(keys)
		resultK = keys[0]
	}

	return Result{
		N: len(cases), K: resultK,
		RecallAtK:    sumRecall / denom,
		PrecisionAtK: sumPrecision / denom,
		MRR:          sumRR / denom,
		MAP:          sumAP / denom,
		NDCGAtK:      sumNDCG / denom,
		PerCase:      perCase,

		HitRateAtK:       float64(hit) / denom,
		NoResultAccuracy: noResultAccuracy,
		LatencyMS:        latencySummary(latencies),
	}, nil
}

// latencySummary picks the nearest-rank p50 and p95, rounding half to even as
// Python's round does.
func latencySummary(ms []float64) map[string]float64 {
	out := map[string]float64{}
	if len(ms) == 0 {
		return out
	}
	sort.Float64s(ms)
	for name, p := range map[string]float64{"p50": 0.5, "p95": 0.95} {
		v := ms[int(math.RoundToEven(p*float64(len(ms)-1)))]
		out[name] = math.Round(v*1000) / 1000
	}
	return out
}

func toSet(items []string) map[string]bool {
	out := make(map[string]bool, len(items))
	for _, s := range items {
		out[s] = true
	}
	return out
}

func head(items []string, k int) []string {
	if k < 0 {
		k = 0
	}
	if k > len(items) {
		k = len(items)
	}
	return items[:k]
}
