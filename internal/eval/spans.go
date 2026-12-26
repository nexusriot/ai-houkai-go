package eval

import (
	"errors"
	"fmt"
	"strings"
)

// Span names an answer by what it says instead of by id: any memory filed
// from Source whose text contains Text. Ids change when a document is chunked
// differently and the words do not, so a gold set written in spans survives
// rechunking.
type Span struct {
	Source string `json:"source"`
	Text   string `json:"text"`
}

// Resolver turns what a gold set may write by hand into full memory ids. A nil
// function leaves that kind of reference as it is.
type Resolver struct {
	// ID completes an id prefix.
	ID func(id string) (string, error)
	// Span returns the ids of the memories a span names; none is not an error
	// here, Resolve makes it one.
	Span func(span Span) ([]string, error)
}

// Resolve replaces the case's id prefixes and spans with full ids. A reference
// that names nothing is an error, not a silent zero score: a typo, or a
// passage the document no longer has, would otherwise look like a ranking
// regression.
func (c *Case) Resolve(r Resolver) error {
	if r.ID != nil {
		if err := c.resolveIDs(r.ID); err != nil {
			return err
		}
	}
	if len(c.Spans) == 0 {
		return nil
	}
	if r.Span == nil {
		return errors.New("'spans' need a store to be looked up in")
	}
	seen := map[string]bool{}
	for _, span := range c.Spans {
		ids, err := r.Span(span)
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			return fmt.Errorf("no memory from source '%s' contains %q", span.Source, span.Text)
		}
		for _, id := range ids {
			if !seen[id] {
				seen[id] = true
				c.RelevantIDs = append(c.RelevantIDs, id)
			}
		}
	}
	return nil
}

// SpanText is how a span's text and a memory's are compared: runs of white
// space count as one space, since rechunking and reflowing move line breaks.
func SpanText(s string) string { return strings.Join(strings.Fields(s), " ") }

func parseSpans(v any) ([]Span, error) {
	invalid := errors.New("'spans' must be a non-empty list of {\"source\": str, \"text\": str}")
	list, ok := v.([]any)
	if !ok || len(list) == 0 {
		return nil, invalid
	}
	out := make([]Span, len(list))
	for i, item := range list {
		obj, ok := item.(map[string]any)
		if !ok {
			return nil, invalid
		}
		source, _ := obj["source"].(string)
		text, _ := obj["text"].(string)
		if source == "" || SpanText(text) == "" {
			return nil, invalid
		}
		out[i] = Span{Source: source, Text: text}
	}
	return out, nil
}
