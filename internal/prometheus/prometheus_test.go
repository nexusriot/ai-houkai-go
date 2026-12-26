package prometheus

import (
	"math"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The text format, checked line by line against its grammar (0.0.4). Port of
// upstream's tests/test_metrics.py::TestPrometheus._check.
const name = `[a-zA-Z_:][a-zA-Z0-9_:]*`

var (
	sampleRE = regexp.MustCompile(`^(` + name + `)(?:\{((?:[a-zA-Z_][a-zA-Z0-9_]*="(?:[^"\\\n]|\\\\|\\"|\\n)*",?)*)\})? ` +
		`(-?(?:\d+(?:\.\d+)?(?:[eE][+-]?\d+)?|Inf|NaN))$`)
	helpRE = regexp.MustCompile(`^# HELP (` + name + `) \S.*$`)
	typeRE = regexp.MustCompile(`^# TYPE (` + name + `) (counter|gauge|summary|histogram|untyped)$`)
)

type row struct {
	labels string
	value  float64
}

// Check parses page strictly and returns its samples by name.
func check(t *testing.T, page string) map[string][]row {
	t.Helper()
	if !strings.HasSuffix(page, "\n") || strings.Contains(page, "\n\n") {
		t.Fatalf("the page must end in one newline and hold no blank line:\n%s", page)
	}
	families, helped, samples := map[string]string{}, map[string]bool{}, map[string][]row{}
	current := ""
	for _, line := range strings.Split(strings.TrimSuffix(page, "\n"), "\n") {
		if m := helpRE.FindStringSubmatch(line); m != nil {
			if helped[m[1]] {
				t.Fatalf("two HELP lines for %s", m[1])
			}
			helped[m[1]], current = true, m[1]
			continue
		}
		if m := typeRE.FindStringSubmatch(line); m != nil {
			if _, twice := families[m[1]]; m[1] != current || twice {
				t.Fatalf("TYPE must follow the HELP of its family, once: %q", line)
			}
			families[m[1]] = m[2]
			continue
		}
		m := sampleRE.FindStringSubmatch(line)
		if m == nil {
			t.Fatalf("not a sample line: %q", line)
		}
		kind := families[current]
		inFamily := m[1] == current || (kind == "summary" && (m[1] == current+"_sum" || m[1] == current+"_count"))
		if !inFamily {
			t.Fatalf("%s outside its family %s", m[1], current)
		}
		if kind == "counter" && !strings.HasSuffix(m[1], "_total") {
			t.Fatalf("counter %s does not end in _total", m[1])
		}
		value, err := strconv.ParseFloat(m[3], 64)
		if err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		for _, seen := range samples[m[1]] {
			if seen.labels == m[2] {
				t.Fatalf("%s repeats the label set %q", m[1], m[2])
			}
		}
		samples[m[1]] = append(samples[m[1]], row{m[2], value})
	}
	if len(families) != len(helped) {
		t.Fatalf("families %v, helped %v", families, helped)
	}
	return samples
}

func has(rows []row, labels string, value float64) bool {
	for _, r := range rows {
		if r.labels == labels && r.value == value {
			return true
		}
	}
	return false
}

func TestAScrapeIsWellFormed(t *testing.T) {
	// Shaped as MemoryStore.Metrics builds it: typed maps and Go numbers.
	metrics := map[string]any{
		"uptime_seconds": 12.5,
		"count":          1,
		"calls":          map[string]int{"recall": 2, "remember": 1},
		"recall_latency_ms": map[string]any{
			"count": 2, "sum": 3.5, "avg": 1.75, "max": 2.25, "p50": 1.25, "p95": 2.25, "p99": 2.25},
		"recall_stage_ms": map[string]any{
			"query": map[string]any{"count": 2, "sum": 1.5, "avg": 0.75, "max": 1.0},
			"score": map[string]any{"count": 2, "sum": 0.5, "avg": 0.25, "max": 0.3},
		},
	}
	samples := check(t, Render(metrics, nil))
	if got := samples["ai_houkai_memories"]; len(got) != 1 || got[0] != (row{"", 1}) {
		t.Errorf("memories = %v", got)
	}
	if !has(samples["ai_houkai_calls_total"], `op="recall"`, 2) {
		t.Errorf("calls = %v", samples["ai_houkai_calls_total"])
	}
	if !has(samples["ai_houkai_recall_latency_seconds_count"], "", 2) {
		t.Errorf("count = %v", samples["ai_houkai_recall_latency_seconds_count"])
	}
	quantiles := map[string]bool{}
	for _, r := range samples["ai_houkai_recall_latency_seconds"] {
		quantiles[r.labels] = true
	}
	if len(quantiles) != 3 || !quantiles[`quantile="0.5"`] || !quantiles[`quantile="0.95"`] || !quantiles[`quantile="0.99"`] {
		t.Errorf("quantiles = %v", quantiles)
	}
	if !has(samples["ai_houkai_recall_stage_seconds_count"], `stage="query"`, 2) {
		t.Errorf("stage count = %v", samples["ai_houkai_recall_stage_seconds_count"])
	}
	// Seconds, not the milliseconds of the JSON form.
	if got := samples["ai_houkai_recall_latency_seconds_sum"]; len(got) != 1 || math.Abs(got[0].value-0.0035) > 1e-9 {
		t.Errorf("sum = %v, want 0.0035", got)
	}
	if !has(samples["ai_houkai_recall_stage_max_seconds"], `stage="query"`, 0.001) {
		t.Errorf("stage max = %v", samples["ai_houkai_recall_stage_max_seconds"])
	}
	if _, ok := samples["ai_houkai_quota_max_memories"]; ok {
		t.Error("quota families without a cap")
	}
}

func TestAnIdleStoreAndACapAreWellFormedToo(t *testing.T) {
	idle := map[string]any{"uptime_seconds": 0.0, "count": 0, "calls": map[string]int{},
		"recall_latency_ms": map[string]any{"count": 0, "sum": 0.0, "avg": 0.0, "max": 0.0, "p50": 0.0, "p95": 0.0, "p99": 0.0},
		"recall_stage_ms":   map[string]any{}}
	samples := check(t, Render(idle, map[string]any{"max": 10, "used": 3, "evicted_total": 2, "rejected_total": 1}))
	for family, want := range map[string]float64{
		"ai_houkai_quota_max_memories": 10, "ai_houkai_quota_used_memories": 3,
		"ai_houkai_quota_evicted_total": 2, "ai_houkai_quota_rejected_total": 1,
		"ai_houkai_recall_latency_seconds_count": 0,
	} {
		if got := samples[family]; len(got) != 1 || got[0] != (row{"", want}) {
			t.Errorf("%s = %v, want %v", family, got, want)
		}
	}
	if _, ok := samples["ai_houkai_recall_stage_seconds_sum"]; ok {
		t.Error("stage samples for a store that never recalled")
	}
	// Nothing at all is a page too, and so is one that went through JSON.
	check(t, Render(nil, nil))
	check(t, Render(map[string]any{"count": float64(4), "calls": map[string]any{"recall": float64(2)}}, nil))
}

func TestALabelValueIsEscaped(t *testing.T) {
	page := Render(map[string]any{"calls": map[string]int{"odd\"op\\name\n": 1}}, nil)
	check(t, page)
	if !strings.Contains(page, `op="odd\"op\\name\n"`) {
		t.Errorf("the label is not escaped:\n%s", page)
	}
}

func TestNumbersAreWrittenAsTheFormatReadsThem(t *testing.T) {
	for v, want := range map[float64]string{0: "0.0", 1: "1.0", 0.0035: "0.0035", 1e-7: "1e-07",
		1e21: "1e+21", math.Inf(1): "Inf", math.Inf(-1): "-Inf"} {
		if got := float(v); got != want {
			t.Errorf("float(%v) = %q, want %q", v, got, want)
		}
	}
	if got := float(math.NaN()); got != "NaN" {
		t.Errorf("float(NaN) = %q", got)
	}
}
