package entities

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCases(t *testing.T) {
	raw, err := os.ReadFile("testdata/entities_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Text     string
		Entities []string
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		if got := Extract(c.Text, nil); !slices.Equal(got, c.Entities) {
			t.Errorf("%q: got %q, want %q", c.Text, got, c.Entities)
		}
	}
}

func TestGenericNamesSayNothing(t *testing.T) {
	for _, name := range []string{
		"utils", "README", "app.js", "os.path", "TODO", "/app", "index", "package.json",
		"main.py", "src/main.py", "console.log", "Bash", "content", "MAX_SIZE", "12.5", "x",
	} {
		if !IsGeneric(name) {
			t.Errorf("%q is not generic", name)
		}
		if got := Extract(fmt.Sprintf("we use `%s` and %s here", name, name), nil); slices.Contains(got, name) {
			t.Errorf("%q was extracted", name)
		}
	}
}

func TestSpecificNamesPass(t *testing.T) {
	for _, name := range []string{"ChatStore", "kestrel-infra", "Kubernetes", "PgBouncer",
		"store.baseURL", "docs/ROLLOUT_PLAN.md"} {
		if IsGeneric(name) {
			t.Errorf("%q is generic", name)
		}
	}
}

func TestSpellingsThatAreOneName(t *testing.T) {
	for _, p := range [][2]string{
		{"src/Main.zig", "main"}, {"API  Gateway", "api gateway"}, {"Café", "Cafe\u0301"},
		{"mcp_server.py", "mcp_server"}, {"Straße", "STRASSE"}, {"\u13a0", "\uab70"},
	} {
		if Key(p[0]) != Key(p[1]) {
			t.Errorf("%q → %q, %q → %q", p[0], Key(p[0]), p[1], Key(p[1]))
		}
	}
	if Key("ChatStore.send") == Key("ChatStore") {
		t.Error("a method is not its class")
	}
}

// Expected values taken from the Python implementation.
func TestLookarounds(t *testing.T) {
	for text, want := range map[string][]string{
		"été_x and a_é":             {},
		"see src/дом/Файл.py":       {"src/дом/Файл.py"},
		"at xhttps://Host.com/Page": {"Host"},
		"Kestrel’s port, Kestrel's": {"Kestrel"},
		"a\u00a0Kestrel\u3000box":   {"Kestrel"},
	} {
		if got := Extract(text, nil); !slices.Equal(got, want) {
			t.Errorf("%q: got %q, want %q", text, got, want)
		}
	}
}

func TestTheListIsCapped(t *testing.T) {
	var names []string
	for i := range 60 {
		names = append(names, fmt.Sprintf("`some-tool-%d`", i))
	}
	if got := Extract(strings.Join(names, " and "), nil); len(got) != MaxEntities {
		t.Errorf("got %d", len(got))
	}
}

func TestTheRegistryAddsFoldsAndBlocks(t *testing.T) {
	r := &Registry{People: map[string]any{"ana": map[string]any{}}, Projects: []string{"alpha"},
		Aliases: map[string]string{"k8s": "Kubernetes"}, Blocked: []string{"Envoy"}}
	for text, want := range map[string][]string{
		"on K8S, ana ran alpha behind Envoy": {"alpha", "ana", "Kubernetes"},
		"the Kubernetes API":                 {"Kubernetes"},
		"banana, anaé and éana are not":      {},
	} {
		if got := Extract(text, r); !slices.Equal(got, want) {
			t.Errorf("%q: got %q, want %q", text, got, want)
		}
	}
}

func TestRegistryRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), RegistryFile("0123456789ab"))
	r, err := LoadRegistry(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := Extract("we run Kestrel", r); !slices.Equal(got, []string{"Kestrel"}) {
		t.Errorf("empty registry: %q", got)
	}
	r.People["ana"] = map[string]any{"role": "ops"}
	r.Aliases["bird"] = "Kestrel"
	if err := r.Save(path); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := `{
  "people": {
    "ana": {
      "role": "ops"
    }
  },
  "projects": [],
  "aliases": {
    "bird": "Kestrel"
  },
  "blocked": []
}
`
	if string(raw) != want {
		t.Errorf("got %s", raw)
	}
	if r, err = LoadRegistry(path); err != nil {
		t.Fatal(err)
	}
	if got := Extract("ana moved bird", r); !slices.Equal(got, []string{"ana", "Kestrel"}) {
		t.Errorf("got %q", got)
	}
	// The zero value must stay readable too.
	if err := new(Registry).Save(path); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRegistry(path); err != nil {
		t.Error(err)
	}
}

func TestARegistryOfTheWrongShapeIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "entities.x.json")
	for content, want := range map[string]string{
		`{"blocked": {}}`:   "'blocked' must be a JSON array",
		`{"people": []}`:    "'people' must be a JSON object",
		`{"aliases": null}`: "'aliases' must be a JSON object",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadRegistry(path); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", content, err)
		}
	}
}

func TestCheck(t *testing.T) {
	for _, bad := range [][]string{{"a;b"}, {""}, {" \t"}, {"a\nb"}, {strings.Repeat("x", 200)}} {
		if got, err := Check(bad); err == nil {
			t.Errorf("%q passed as %q", bad, got)
		}
	}
	got, err := Check([]string{" Billing   Team ", "Ops", "ops", strings.Repeat("é", MaxNameChars)})
	if err != nil || !slices.Equal(got, []string{"Billing Team", "Ops", strings.Repeat("é", MaxNameChars)}) {
		t.Errorf("got %q, %v", got, err)
	}
	if got, err := Check(nil); err != nil || got == nil || len(got) != 0 {
		t.Errorf("an empty list is a valid answer: %#v, %v", got, err)
	}
	if _, err := Check([]string{"a;b"}); err.Error() != "entity 'a;b' must not contain ';' or a newline" {
		t.Error(err)
	}
}

func TestOverlapWeighsRareNamesMore(t *testing.T) {
	pool := [][]string{{"Kestrel"}, {"Kestrel"}, {"Kestrel", "Hetzner"}, {"Hetzner"}, {}}
	got := IDFOverlap([]string{"Kestrel", "Hetzner", "KESTREL"}, pool)
	if math.Abs(got[2].Share-1) > 1e-12 || got[4].Share != 0 {
		t.Errorf("got %+v", got)
	}
	if !(got[3].Share > got[0].Share && got[0].Share > 0) {
		t.Errorf("got %+v", got)
	}
	if !slices.Equal(got[2].Names, []string{"Kestrel", "Hetzner"}) {
		t.Errorf("got %+v", got[2])
	}
	for _, query := range [][]string{{"Nobody"}, nil} {
		if got := IDFOverlap(query, pool); len(got) != 5 || got[0].Share != 0 || len(got[0].Names) != 0 {
			t.Errorf("%q: got %+v", query, got)
		}
	}
}

func TestAuto(t *testing.T) {
	for _, c := range []struct {
		env              string
		configured, want bool
	}{{"", false, false}, {"", true, true}, {"1", false, true}, {" ON ", false, true}, {"0", true, false}} {
		t.Setenv(Env, c.env)
		if got := Auto(c.configured) != nil; got != c.want {
			t.Errorf("%+v: got %v", c, got)
		}
	}
}
