package eval

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
)

// Metrics is one run's scores by name. A nil value was not computable, such as
// no_result_accuracy when no case expects an empty answer.
type Metrics map[string]*float64

// GatedMetrics are what a baseline comparison fails on. The other metrics are
// reported, but these three are the ones a user notices.
var GatedMetrics = []string{"recall_at_k", "ndcg_at_k", "no_result_accuracy"}

// DefaultTolerance is how far a gated metric may drop before a check fails.
const DefaultTolerance = 0.02

// CheckBaseline lists the gated metrics that fell more than tolerance below
// baseline; an empty list means the run passes. A metric the baseline never
// recorded is not compared; one it did record and this run cannot compute is a
// failure.
func CheckBaseline(metrics, baseline Metrics, tolerance float64) []string {
	failures := []string{}
	for _, name := range GatedMetrics {
		want, got := baseline[name], metrics[name]
		if want == nil || (got != nil && *got >= *want-tolerance) {
			continue
		}
		shown := "nothing"
		if got != nil {
			shown = fmt.Sprintf("%.4f", *got)
		}
		failures = append(failures, fmt.Sprintf(
			"%s: %s is below the baseline %.4f (tolerance %.6g)", name, shown, *want, tolerance))
	}
	return failures
}

// LoadBaseline returns the metrics path records for a ranking configuration.
func LoadBaseline(path, config string) (Metrics, error) {
	_, configs, err := readBaseline(path)
	if err != nil {
		return nil, err
	}
	raw, ok := configs[config]
	if !ok {
		return nil, fmt.Errorf("%s has no baseline for '%s'", path, config)
	}
	var m Metrics
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, fmt.Errorf("%s: the baseline for '%s' is not a set of metrics", path, config)
	}
	return m, nil
}

// WriteBaseline records one configuration's metrics in path, creating the file
// or keeping the other configurations already in it. embedder names the model
// the scores were measured with.
func WriteBaseline(path, config string, m Metrics, embedder string) error {
	doc, configs, err := readBaseline(path)
	if errors.Is(err, fs.ErrNotExist) {
		doc, configs = map[string]json.RawMessage{}, map[string]json.RawMessage{}
	} else if err != nil {
		return err
	}
	if configs[config], err = json.Marshal(m); err != nil {
		return err
	}
	for key, v := range map[string]any{
		"configs":  configs,
		"built_at": float64(time.Now().UnixNano()) / 1e9,
		"embedder": embedder,
	} {
		if doc[key], err = json.Marshal(v); err != nil {
			return err
		}
	}
	if err := sidecar.WriteJSON(path, doc); err != nil {
		return err
	}
	// Unlike the store's own files, a baseline is meant to be shared.
	return os.Chmod(path, 0o644)
}

// readBaseline returns the whole document, so rewriting it keeps keys this
// port does not know, and its per-configuration entries.
func readBaseline(path string) (doc, configs map[string]json.RawMessage, err error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	invalid := fmt.Errorf("%s: not a baseline file", path)
	if json.Unmarshal(raw, &doc) != nil || doc == nil {
		return nil, nil, invalid
	}
	configs = map[string]json.RawMessage{}
	if v, ok := doc["configs"]; ok {
		if json.Unmarshal(v, &configs) != nil || bytes.Equal(v, []byte("null")) {
			return nil, nil, invalid
		}
	}
	return doc, configs, nil
}
