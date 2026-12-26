package memory

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// ScopeFields are the metadata keys of a scope, widest first.
var ScopeFields = []string{"owner_id", "agent_id", "session_id"}

// Scope partitions one collection: a store working in a scope stamps what it
// writes and sees only the rows that carry every value the scope names. A
// level left empty is open. The zero Scope is no scope at all.
//
// A scope partitions; it does not authenticate.
type Scope struct {
	OwnerID   string
	AgentID   string
	SessionID string
}

// ErrScope is returned when a scope is malformed, when nesting would change a
// level already set, and by whole-store operations called inside a scope.
var ErrScope = errors.New("scope error")

// IsZero reports whether no level is set.
func (sc Scope) IsZero() bool { return sc == Scope{} }

// AsMap returns the levels that are set, by metadata key.
func (sc Scope) AsMap() map[string]string {
	out := map[string]string{}
	if sc.OwnerID != "" {
		out["owner_id"] = sc.OwnerID
	}
	if sc.AgentID != "" {
		out["agent_id"] = sc.AgentID
	}
	if sc.SessionID != "" {
		out["session_id"] = sc.SessionID
	}
	return out
}

// Matches reports whether a row with the given metadata belongs to the scope:
// it carries every value the scope names. Every row matches the zero Scope.
func (sc Scope) Matches(meta map[string]string) bool {
	for k, v := range sc.AsMap() {
		if meta[k] != v {
			return false
		}
	}
	return true
}

// Contains reports whether a memory belongs to the scope.
func (sc Scope) Contains(m Memory) bool {
	return (sc.OwnerID == "" || sc.OwnerID == m.OwnerID) &&
		(sc.AgentID == "" || sc.AgentID == m.AgentID) &&
		(sc.SessionID == "" || sc.SessionID == m.SessionID)
}

// Narrow returns the scope with the levels of inner added. Changing a level
// that is already set is an error.
func (sc Scope) Narrow(inner Scope) (Scope, error) {
	out := sc
	for _, lv := range []struct {
		name     string
		cur, add string
		dst      *string
	}{
		{"owner_id", sc.OwnerID, inner.OwnerID, &out.OwnerID},
		{"agent_id", sc.AgentID, inner.AgentID, &out.AgentID},
		{"session_id", sc.SessionID, inner.SessionID, &out.SessionID},
	} {
		if lv.add == "" {
			continue
		}
		if lv.cur != "" && lv.cur != lv.add {
			return Scope{}, fmt.Errorf("%w: %s is %q here and cannot be changed to %q", ErrScope, lv.name, lv.cur, lv.add)
		}
		*lv.dst = lv.add
	}
	return out, out.Validate()
}

// maxScopeValue bounds one scope value, in characters.
const maxScopeValue = 256

// Validate refuses values a metadata filter or a header could not carry.
func (sc Scope) Validate() error {
	for _, k := range ScopeFields {
		v := sc.AsMap()[k]
		if err := encodable(v, k); err != nil {
			return fmt.Errorf("%w: %s", ErrScope, err)
		}
		control := strings.IndexFunc(v, func(r rune) bool { return r < ' ' }) >= 0
		if strings.TrimSpace(v) != v || utf8.RuneCountInString(v) > maxScopeValue || control {
			return fmt.Errorf("%w: %s must be at most %d characters, with no control characters and no space at either end — got %q",
				ErrScope, k, maxScopeValue, clipRunes(v, 60))
		}
	}
	return nil
}

// String names the scope for a message.
func (sc Scope) String() string {
	if sc.IsZero() {
		return "(no scope)"
	}
	parts := []string{}
	for _, k := range ScopeFields {
		if v := sc.AsMap()[k]; v != "" {
			parts = append(parts, k+"="+v)
		}
	}
	return strings.Join(parts, " ")
}
