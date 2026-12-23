package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
)

// wireItem is a memory to store as a client sends it.
type wireItem struct {
	Text       string     `json:"text"`
	Type       MemoryType `json:"type"`
	Tags       []string   `json:"tags"`
	Importance *float32   `json:"importance"`
	Source     string     `json:"source"`
	Polarity   int        `json:"polarity"`
	ExpiresAt  *float64   `json:"expires_at"`
	TTLSeconds *float64   `json:"ttl_seconds"`
	Pinned     bool       `json:"pinned"`
	Trust      TrustLevel `json:"trust"`
	ValidFrom  *float64   `json:"valid_from"`
	ValidUntil *float64   `json:"valid_until"`
	Entities   []string   `json:"entities"`
}

type wireDiary struct {
	Agent          string   `json:"agent"`
	Entry          string   `json:"entry"`
	Topic          string   `json:"topic"`
	Project        string   `json:"project"`
	Importance     *float32 `json:"importance"`
	IdempotencyKey string   `json:"idempotency_key"`
}

// decodeStrict refuses a field it does not know: a misspelled one would
// otherwise be lost in silence.
func decodeStrict(raw json.RawMessage, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return validationErrorf("%s", strings.TrimPrefix(err.Error(), "json: "))
	}
	return nil
}

func parseWireItem(raw json.RawMessage) CheckpointItem {
	var w wireItem
	if json.Unmarshal(raw, &w.Text) != nil { // a bare string is a text
		if err := decodeStrict(raw, &w); err != nil {
			return CheckpointItem{Err: err}
		}
	}
	return CheckpointItem{RememberItem: RememberItem{Text: w.Text, RememberOpts: RememberOpts{
		Type: w.Type, Tags: w.Tags, Importance: w.Importance, Source: w.Source,
		Polarity: w.Polarity, ExpiresAt: w.ExpiresAt, TTLSeconds: w.TTLSeconds,
		Pinned: w.Pinned, Trust: w.Trust, ValidFrom: w.ValidFrom, ValidUntil: w.ValidUntil,
		Entities: w.Entities,
	}}}
}

// CheckpointJSON is Checkpoint for items and a diary entry in the form a
// client sends them. A malformed one is reported like any other bad item; diary
// may be empty or null.
func (s *MemoryStore) CheckpointJSON(ctx context.Context, items []json.RawMessage,
	diary json.RawMessage, threshold float32) (CheckpointResult, error) {

	parsed := make([]CheckpointItem, len(items))
	for i, raw := range items {
		parsed[i] = parseWireItem(raw)
	}
	var entry *DiaryEntry
	var bad error
	if text := bytes.TrimSpace(diary); len(text) > 0 && string(text) != "null" {
		var w wireDiary
		if bad = decodeStrict(diary, &w); bad == nil {
			entry = &DiaryEntry{Agent: w.Agent, Entry: w.Entry, Topic: w.Topic,
				Project: w.Project, Importance: w.Importance, IdempotencyKey: w.IdempotencyKey}
		}
	}
	res, err := s.Checkpoint(ctx, parsed, entry, threshold)
	if err == nil && bad != nil {
		res.Errors = append(res.Errors, CheckpointError{Error: "diary: " + bad.Error()})
	}
	return res, err
}
