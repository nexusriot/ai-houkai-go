package eval

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
)

// LoadGoldset parses a JSONL gold set — one case per line. Blank lines and
// lines starting with '#' are skipped. Same format as the Python CLI's, so one
// gold set serves both ports.
func LoadGoldset(path string) ([]Case, error) {
	return LoadGoldsetResolved(path, nil)
}

// LoadGoldsetResolved is LoadGoldset with every memory id passed through
// resolve, so a gold set written by eye can use id prefixes. An id that does
// not resolve is an error, not a silent zero score: a typo would otherwise
// look like a ranking regression.
func LoadGoldsetResolved(path string, resolve func(id string) (string, error)) ([]Case, error) {
	return LoadGoldsetWith(path, Resolver{ID: resolve})
}

// LoadGoldsetWith is LoadGoldset with every case resolved against a store:
// id prefixes completed and spans looked up (see Case.Resolve).
func LoadGoldsetWith(path string, resolver Resolver) ([]Case, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cases []Case
	for i, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		var v any
		if err := json.Unmarshal([]byte(trimmed), &v); err != nil {
			return nil, fmt.Errorf("%s:%d: invalid JSON — %w", path, i+1, err)
		}
		obj, ok := v.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s:%d: expected a JSON object", path, i+1)
		}
		c, err := ParseCase(obj)
		if err == nil {
			err = c.Resolve(resolver)
		}
		if err != nil {
			return nil, fmt.Errorf("%s:%d: %w", path, i+1, err)
		}
		cases = append(cases, c)
	}
	if len(cases) == 0 {
		return nil, fmt.Errorf("%s: no evaluation cases found", path)
	}
	return cases, nil
}

func (c *Case) resolveIDs(resolve func(string) (string, error)) error {
	for i, id := range c.RelevantIDs {
		full, err := resolve(id)
		if err != nil {
			return err
		}
		c.RelevantIDs[i] = full
	}
	if c.Judgments == nil {
		return nil
	}
	judgments := make(map[string]int, len(c.Judgments))
	for id, grade := range c.Judgments {
		full, err := resolve(id)
		if err != nil {
			return err
		}
		judgments[full] = grade
	}
	c.Judgments = judgments
	return nil
}

// ParseCase builds a case from one decoded gold-set entry, as found in a JSONL
// line or an eval_recall argument. The error says what is wrong with it.
func ParseCase(obj map[string]any) (Case, error) {
	var c Case
	if obj == nil {
		return c, errors.New("expected an object")
	}
	if q := obj["query"]; q == nil || q == "" {
		return c, errors.New("missing 'query'")
	}
	var err error
	if c.Query, err = stringField(obj, "query"); err != nil {
		return c, err
	}

	ids, judgments, spans := obj["relevant_ids"], obj["judgments"], obj["spans"]
	if v, present := obj["expect_no_results"]; present {
		b, ok := v.(bool)
		if !ok {
			return c, errors.New("'expect_no_results' must be true or false")
		}
		c.ExpectNoResults = b
	}
	var given []string
	if ids != nil {
		given = append(given, "relevant_ids")
	}
	if judgments != nil {
		given = append(given, "judgments")
	}
	if spans != nil {
		given = append(given, "spans")
	}
	if c.ExpectNoResults {
		given = append(given, "expect_no_results")
	}
	if len(given) > 1 {
		return c, fmt.Errorf("give exactly one of relevant_ids, judgments, "+
			"expect_no_results — got %s", strings.Join(given, " and "))
	}

	switch {
	case judgments != nil:
		if c.Judgments, err = parseJudgments(judgments); err != nil {
			return c, err
		}
	case spans != nil:
		if c.Spans, err = parseSpans(spans); err != nil {
			return c, err
		}
	case !c.ExpectNoResults:
		if list, ok := ids.([]any); !ok || len(list) == 0 {
			return c, errors.New("'relevant_ids' must be a non-empty list (or give " +
				"'judgments' or 'expect_no_results')")
		}
		if c.RelevantIDs, err = stringList(obj, "relevant_ids"); err != nil {
			return c, err
		}
	}

	if c.Tags, err = stringList(obj, "tags"); err != nil {
		return c, err
	}
	if v := obj["k"]; v != nil {
		k, ok := v.(float64)
		if !ok || k != math.Trunc(k) || k < 1 || k > math.MaxInt32 {
			return c, errors.New("'k' must be a positive integer")
		}
		c.K = int(k)
	}
	if v := obj["min_cosine"]; v != nil {
		f, ok := v.(float64)
		if !ok {
			return c, errors.New("'min_cosine' must be a number")
		}
		f32 := float32(f)
		c.MinCosine = &f32
	}
	for name, dst := range map[string]*string{
		"mode": &c.Mode, "type": &c.Type, "tag": &c.Tag, "source": &c.Source,
	} {
		if *dst, err = stringField(obj, name); err != nil {
			return c, err
		}
	}
	return c, nil
}

func parseJudgments(v any) (map[string]int, error) {
	invalid := fmt.Errorf("'judgments' must map ids to integers 0..%d", MaxGrade)
	raw, ok := v.(map[string]any)
	if !ok {
		return nil, invalid
	}
	out := make(map[string]int, len(raw))
	relevant := false
	for id, g := range raw {
		grade, ok := g.(float64)
		if !ok || grade != math.Trunc(grade) || grade < 0 || grade > MaxGrade {
			return nil, invalid
		}
		out[id] = int(grade)
		relevant = relevant || grade >= 1
	}
	if !relevant {
		return nil, errors.New("'judgments' must grade at least one id 1 or higher")
	}
	return out, nil
}

// stringField reads an optional string; absent and null are both "".
func stringField(obj map[string]any, name string) (string, error) {
	v := obj[name]
	if v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("'%s' must be a string", name)
	}
	return s, nil
}

// stringList reads an optional list of strings; absent and null are both nil.
func stringList(obj map[string]any, name string) ([]string, error) {
	v := obj[name]
	if v == nil {
		return nil, nil
	}
	list, ok := v.([]any)
	if !ok {
		return nil, fmt.Errorf("'%s' must be a list", name)
	}
	out := make([]string, len(list))
	for i, item := range list {
		if out[i], ok = item.(string); !ok {
			return nil, fmt.Errorf("'%s' must contain only strings", name)
		}
	}
	return out, nil
}
