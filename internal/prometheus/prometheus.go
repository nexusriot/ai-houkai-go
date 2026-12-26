// Package prometheus renders a store's runtime metrics in the Prometheus text
// exposition format (version 0.0.4).
//
// Standard library only: the format is lines of text, and a client library
// would bring a registry this process has no use for. Render takes what
// MemoryStore.Metrics returns, so anything that can reach those numbers can
// expose them.
package prometheus

import (
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

// ContentType is the media type of a scrape.
const ContentType = "text/plain; version=0.0.4; charset=utf-8"

var quantiles = [][2]string{{"p50", "0.5"}, {"p95", "0.95"}, {"p99", "0.99"}}

var labelEscaper = strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`)

type page struct{ lines []string }

func (p *page) family(name, kind, text string) {
	p.lines = append(p.lines, "# HELP "+name+" "+text, "# TYPE "+name+" "+kind)
}

// sample writes one line; labels come as name, value pairs.
func (p *page) sample(name, value string, labels ...string) {
	if len(labels) == 0 {
		p.lines = append(p.lines, name+" "+value)
		return
	}
	inside := make([]string, 0, len(labels)/2)
	for i := 0; i+1 < len(labels); i += 2 {
		inside = append(inside, labels[i]+`="`+labelEscaper.Replace(labels[i+1])+`"`)
	}
	p.lines = append(p.lines, name+"{"+strings.Join(inside, ",")+"} "+value)
}

// Render is metrics (and the store's quota status, when there is a cap) as one
// Prometheus scrape. Latencies are in seconds, as the format expects.
func Render(metrics, quota map[string]any) string {
	p := &page{}

	p.family("ai_houkai_uptime_seconds", "gauge",
		"Seconds since this process opened the store.")
	p.sample("ai_houkai_uptime_seconds", float(number(metrics["uptime_seconds"])))

	p.family("ai_houkai_memories", "gauge", "Memories in the collection.")
	p.sample("ai_houkai_memories", whole(metrics["count"]))

	p.family("ai_houkai_calls_total", "counter",
		"Store operations since this process opened the store.")
	calls := table(metrics["calls"])
	for _, op := range sortedKeys(calls) {
		p.sample("ai_houkai_calls_total", whole(calls[op]), "op", op)
	}

	latency := table(metrics["recall_latency_ms"])
	p.family("ai_houkai_recall_latency_seconds", "summary",
		"Time taken by a recall; quantiles over the most recent ones.")
	for _, q := range quantiles {
		p.sample("ai_houkai_recall_latency_seconds", seconds(latency[q[0]]), "quantile", q[1])
	}
	p.sample("ai_houkai_recall_latency_seconds_sum", seconds(latency["sum"]))
	p.sample("ai_houkai_recall_latency_seconds_count", whole(latency["count"]))

	p.family("ai_houkai_recall_latency_max_seconds", "gauge",
		"The slowest recall since this process opened the store.")
	p.sample("ai_houkai_recall_latency_max_seconds", seconds(latency["max"]))

	stages := table(metrics["recall_stage_ms"])
	names := sortedKeys(stages)
	p.family("ai_houkai_recall_stage_seconds", "summary",
		"Time a recall spent in one stage, over the recalls that reached it.")
	for _, stage := range names {
		spent := table(stages[stage])
		p.sample("ai_houkai_recall_stage_seconds_sum", seconds(spent["sum"]), "stage", stage)
		p.sample("ai_houkai_recall_stage_seconds_count", whole(spent["count"]), "stage", stage)
	}
	p.family("ai_houkai_recall_stage_max_seconds", "gauge",
		"The longest a recall spent in one stage.")
	for _, stage := range names {
		p.sample("ai_houkai_recall_stage_max_seconds", seconds(table(stages[stage])["max"]),
			"stage", stage)
	}

	if len(quota) > 0 {
		p.family("ai_houkai_quota_max_memories", "gauge", "The cap on memories.")
		p.sample("ai_houkai_quota_max_memories", whole(quota["max"]))
		p.family("ai_houkai_quota_used_memories", "gauge", "Memories counted against the cap.")
		p.sample("ai_houkai_quota_used_memories", whole(quota["used"]))
		p.family("ai_houkai_quota_evicted_total", "counter",
			"Memories removed to stay under the cap.")
		p.sample("ai_houkai_quota_evicted_total", whole(quota["evicted_total"]))
		p.family("ai_houkai_quota_rejected_total", "counter",
			"Writes refused because the cap was reached.")
		p.sample("ai_houkai_quota_rejected_total", whole(quota["rejected_total"]))
	}

	return strings.Join(p.lines, "\n") + "\n"
}

// table reads a string-keyed map of any value type (map[string]any,
// map[string]int, ...): the metrics map is built in Go but may also have been
// through JSON. Anything else is an empty table.
func table(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Map || rv.Type().Key().Kind() != reflect.String {
		return nil
	}
	out := make(map[string]any, rv.Len())
	for it := rv.MapRange(); it.Next(); {
		out[it.Key().String()] = it.Value().Interface()
	}
	return out
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// number is v as a float64; a missing or non-numeric value is 0.
func number(v any) float64 {
	rv := reflect.ValueOf(v)
	switch {
	case !rv.IsValid():
		return 0
	case rv.CanInt():
		return float64(rv.Int())
	case rv.CanUint():
		return float64(rv.Uint())
	case rv.CanFloat():
		return rv.Float()
	}
	return 0
}

func whole(v any) string { return strconv.FormatInt(int64(number(v)), 10) }

func seconds(ms any) string { return float(number(ms) / 1000.0) }

// float writes v the way the format reads it back: the shortest digits that
// round-trip, and the format's own words for the values that are not numbers.
func float(v float64) string {
	switch {
	case math.IsNaN(v):
		return "NaN"
	case math.IsInf(v, 1):
		return "Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	}
	text := strconv.FormatFloat(v, 'g', -1, 64)
	if !strings.ContainsAny(text, ".e") {
		text += ".0"
	}
	return text
}
