package redact

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// python_cases.json holds [input, output] pairs produced by the Python
// redactor on random splices of keywords, separators, token prefixes and
// non-ASCII letters. Regenerate it from redact.py when Version changes.
func TestSameAsPython(t *testing.T) {
	raw, err := os.ReadFile("testdata/python_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases [][2]string
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		got, hit := Secrets(c[0])
		if got != c[1] || hit != (c[0] != c[1]) {
			t.Errorf("Secrets(%q)\n got %q (%v)\nwant %q", c[0], got, hit, c[1])
		}
	}
}

func TestEveryKind(t *testing.T) {
	pem := "-----BEGIN RSA " + "PRIVATE KEY-----\nMII\n"
	for in, want := range map[string]string{
		"a " + pem + "-----END RSA PRIVATE KEY----- b": "a [REDACTED:private-key] b",
		"a " + pem + "cut off":                         "a [REDACTED:private-key]",
		"BEARER  abcdefghijklmnop1234":                 "BEARER  [REDACTED:bearer-token]",
		"sk-" + "abcdefghijklmnop1234":                 "[REDACTED:api-key]",
		"sk_live_" + "abcdefghij12":                    "[REDACTED:api-key]",
		"ghp_" + strings.Repeat("a", 20):               "[REDACTED:github-token]",
		"xoxb-" + "1234567890":                         "[REDACTED:slack-token]",
		"AIza" + strings.Repeat("b", 30):               "[REDACTED:google-key]",
		"AKIA" + "ABCDEFGHIJKLMNOP":                    "[REDACTED:aws-key-id]",
		"eyJabcdefgh.abcdefgh.abcdefgh":                "[REDACTED:jwt]",
		"postgres://bob:s3cret@db/x":                   "postgres://bob:[REDACTED:url-password]@db/x",
		`export MY_API_KEY_2="a b c d"`:                "export MY_API_KEY_2=[REDACTED:assignment]",
		`{"password": "hunter2"}`:                      `{"password": [REDACTED:assignment]}`,
	} {
		if got := Text(in); got != want {
			t.Errorf("Text(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestOrdinaryTextIsNotRedacted(t *testing.T) {
	for _, s := range []string{
		"", "the token = value pair is parsed here", "password: ask the admin",
		"set secret=$SECRET first", "password=<your password>", "token={token}",
		"a sk-learn pipeline", "https://example.com/a:b@c",
		// No word starts where the token does.
		"ésk-abcdefghijklmnop1234", "AKIAABCDEFGHIJKLMNOPé",
	} {
		if got, hit := Secrets(s); got != s || hit {
			t.Errorf("Secrets(%q) = %q, %v", s, got, hit)
		}
	}
}

func TestRedactionIsStable(t *testing.T) {
	once, hit := Secrets("password=hunter2222 Bearer abcdefghijklmnopqrst")
	if !hit {
		t.Fatal("nothing was redacted")
	}
	if again, hit := Secrets(once); hit || again != once {
		t.Errorf("a second pass changed %q to %q", once, again)
	}
}

// A name is found from its separator, so a long run of letters in front of one
// must not make the search quadratic.
func TestLongRunsAreLinear(t *testing.T) {
	start := time.Now()
	Text("é" + strings.Repeat("a", 500_000) + "token=abcdefgh")
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("took %v", took)
	}
}
