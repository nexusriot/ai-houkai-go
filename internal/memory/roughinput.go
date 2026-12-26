package memory

import (
	"math"
	"unicode/utf8"
)

// encodable refuses a value that is not valid UTF-8: what is left of a
// character a client cut in two. The journal, an export and every embedder
// speak JSON, which replaces such bytes, so the row on disk, its content hash
// and its vector would each be of a different text.
func encodable(value, param string) error {
	if utf8.ValidString(value) {
		return nil
	}
	// The position counts characters, as upstream's does, not bytes.
	at := 0
	for rest := value; rest != ""; at++ {
		r, size := utf8.DecodeRuneInString(rest)
		if r == utf8.RuneError && size == 1 {
			break
		}
		rest = rest[size:]
	}
	return validationErrorf("%s has a broken character at position %d (not valid UTF-8)", param, at)
}

// finite refuses NaN and the infinities. NaN passes every range check, being
// neither below nor above anything.
func finite(value float64, param string) error {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return validationErrorf("%s must be a finite number — got %s", param, notANumber(value))
	}
	return nil
}

// notANumber spells NaN and the infinities as upstream's messages do.
func notANumber(value float64) string {
	switch {
	case math.IsInf(value, 1):
		return "inf"
	case math.IsInf(value, -1):
		return "-inf"
	}
	return "nan"
}

// unit clamps an importance to [0, 1]. NaN is refused: it compares false to
// everything and would break every later ranking and JSON export.
func unit(value float32, param string) (float32, error) {
	if math.IsNaN(float64(value)) {
		return 0, validationErrorf("%s must be a number — got nan", param)
	}
	return clamp01(value), nil
}

// finiteWeights refuses a weight that is not a number: one NaN term makes
// every score NaN, and a NaN score sorts anywhere.
func finiteWeights(w HybridWeights) error {
	for _, term := range []struct {
		name  string
		value float32
	}{
		{"cosine", w.Cosine}, {"lexical", w.Lexical}, {"recency", w.Recency},
		{"importance", w.Importance}, {"polarity_weight", w.PolarityWeight},
		{"graph", w.Graph}, {"entity", w.Entity}, {"utility_weight", w.Utility},
	} {
		if err := finite(float64(term.value), "weights."+term.name); err != nil {
			return err
		}
	}
	return nil
}
