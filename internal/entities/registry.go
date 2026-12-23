package entities

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
)

// Registry is what a user has said about names: extra ones, spellings,
// exclusions. Fill or load it before the first lookup: the tables derived from
// it are built once. It is safe for concurrent lookups and must not be copied.
type Registry struct {
	People   map[string]any
	Projects []string
	Aliases  map[string]string // spelling → name
	Blocked  []string

	once       sync.Once
	names      map[string]string
	blocked    set
	spellingRE *regexp.Regexp
}

// RegistryFile names the sidecar of the store with the given key.
func RegistryFile(storeKey string) string { return "entities." + storeKey + ".json" }

// LoadRegistry reads the registry at path. An absent file is an empty
// registry; one of the wrong shape is an error, because ignoring it would
// silently drop a user's exclusions.
func LoadRegistry(path string) (*Registry, error) {
	raw, err := sidecar.ReadJSON(path)
	if err != nil {
		return nil, err
	}
	r := &Registry{People: map[string]any{}, Aliases: map[string]string{}}
	object := func(name string) (map[string]any, error) {
		v, present := raw[name]
		m, ok := v.(map[string]any)
		if present && !ok {
			return nil, fmt.Errorf("%s: '%s' must be a JSON object", path, name)
		}
		return m, nil
	}
	array := func(name string) ([]string, error) {
		v, present := raw[name]
		items, ok := v.([]any)
		if present && !ok {
			return nil, fmt.Errorf("%s: '%s' must be a JSON array", path, name)
		}
		out := make([]string, len(items))
		for i, item := range items {
			out[i] = asString(item)
		}
		return out, nil
	}
	people, err := object("people")
	if err != nil {
		return nil, err
	}
	for name, about := range people {
		r.People[name] = about
	}
	if r.Projects, err = array("projects"); err != nil {
		return nil, err
	}
	aliases, err := object("aliases")
	if err != nil {
		return nil, err
	}
	for spelling, name := range aliases {
		r.Aliases[spelling] = asString(name)
	}
	if r.Blocked, err = array("blocked"); err != nil {
		return nil, err
	}
	return r, nil
}

// Save atomically writes the registry to path.
func (r *Registry) Save(path string) error {
	out := struct {
		People   map[string]any    `json:"people"`
		Projects []string          `json:"projects"`
		Aliases  map[string]string `json:"aliases"`
		Blocked  []string          `json:"blocked"`
	}{r.People, r.Projects, r.Aliases, r.Blocked}
	// A null would be refused when the file is read back.
	if out.People == nil {
		out.People = map[string]any{}
	}
	if out.Projects == nil {
		out.Projects = []string{}
	}
	if out.Aliases == nil {
		out.Aliases = map[string]string{}
	}
	if out.Blocked == nil {
		out.Blocked = []string{}
	}
	return sidecar.WriteJSON(path, out)
}

// Canonical returns the registered spelling of name, or name itself.
func (r *Registry) Canonical(name string) string {
	r.once.Do(r.build)
	if known, ok := r.names[Key(name)]; ok {
		return known
	}
	return name
}

// IsBlocked reports whether the user excluded name.
func (r *Registry) IsBlocked(name string) bool {
	r.once.Do(r.build)
	return r.blocked[Key(name)]
}

// pattern matches any registered spelling (group 1), or is nil without any.
func (r *Registry) pattern() *regexp.Regexp {
	r.once.Do(r.build)
	return r.spellingRE
}

func (r *Registry) build() {
	people, aliases := sortedKeys(r.People), sortedKeys(r.Aliases)
	names := slices.Concat(people, r.Projects)
	for _, a := range aliases {
		names = append(names, r.Aliases[a])
	}
	r.names = map[string]string{}
	for _, n := range names {
		r.names[Key(n)] = n
	}
	for _, a := range aliases {
		r.names[Key(a)] = r.Aliases[a]
	}
	r.blocked = set{}
	for _, b := range r.Blocked {
		r.blocked[Key(b)] = true
	}

	var spellings []string
	for _, s := range append(names, aliases...) {
		if s = strings.TrimFunc(s, isSpace); s != "" {
			spellings = append(spellings, s)
		}
	}
	if len(spellings) == 0 {
		return
	}
	// Longest first: the first alternative that fits wins.
	sort.Slice(spellings, func(i, j int) bool {
		a, b := utf8.RuneCountInString(spellings[i]), utf8.RuneCountInString(spellings[j])
		if a != b {
			return a > b
		}
		return spellings[i] < spellings[j]
	})
	spellings = slices.Compact(spellings)
	for i, s := range spellings {
		spellings[i] = quoteFold(s)
	}
	r.spellingRE = regexp.MustCompile(
		`(?i)(` + strings.Join(spellings, "|") + `)(?:[^` + word + `]|$)`)
}

// quoteFold escapes s for an ignore-case pattern. Python equates the dotted and
// dotless i with the ASCII ones, RE2 does not.
func quoteFold(s string) string {
	var b strings.Builder
	for _, r := range s {
		if strings.ContainsRune("iIİı", r) {
			b.WriteString("[iIİı]")
		} else {
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	return b.String()
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// asString reads a hand-edited value that should have been a string.
func asString(v any) string {
	switch v := v.(type) {
	case string:
		return v
	case nil:
		return "None"
	case bool:
		if v {
			return "True"
		}
		return "False"
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	raw, _ := json.Marshal(v)
	return string(raw)
}
