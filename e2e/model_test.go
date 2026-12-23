//go:build e2e

package e2e

import (
	"testing"
)

// TestSemanticRecall asks in words the memories do not contain, which only a
// real model can match.
func TestSemanticRecall(t *testing.T) {
	if !realModel {
		t.Skip("needs a real embedding model (make e2e-model)")
	}
	s := newSandbox(t)
	const (
		outage = "the database went down because the disk was full"
		diet   = "Maria does not eat meat"
		travel = "we fly to Tokyo on the third of May"
	)
	for _, text := range []string{outage, diet, travel} {
		s.remember(text)
	}
	for query, want := range map[string]string{
		"storage ran out of space and caused an outage": outage,
		"who is a vegetarian?":                          diet,
		"upcoming trip to Japan":                        travel,
	} {
		for _, mode := range []string{"semantic", "hybrid"} {
			got := s.rows("recall", query, "-k", "1", "--mode", mode)
			if len(got) != 1 || got[0].Text != want {
				t.Errorf("%s recall %q = %v, want %q", mode, query, texts(got), want)
			}
		}
	}
	// A relevance floor must be able to tell a match (about 0.35) from noise (below 0.1).
	api, _ := s.startServe("")
	for query, want := range map[string]int{"how to tune a guitar": 0, "who is a vegetarian?": 1} {
		out := api.expect(200, "POST", "/recall", map[string]any{"query": query, "min_cosine": 0.2})
		if got := resultTexts(t, out, "results"); len(got) != want {
			t.Errorf("%q above the floor = %v, want %d", query, got, want)
		}
	}
}
