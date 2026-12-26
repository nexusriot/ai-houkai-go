package privacy

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	email  = "zq.canary+77@example.org"
	card   = "4111 1111 1111 1111"
	phoneN = "+44 20 7946 0958"
	iban   = "GB82 WEST 1234 5698 7654 32"
	ssn    = "219-09-9999"
	secret = "sk-" + "zqcanary0123456789abcdef"
)

var canaries = []string{email, card, phoneN, iban, ssn, secret}

func TestFound(t *testing.T) {
	for _, c := range [][2]string{
		{"write to " + email + " today", "email"},
		{"a.b@c.io.", "email"},
		{"card " + card, "card"},
		{"card 4111-1111-1111-1111", "card"},
		{"card 4111111111111111", "card"},
		{"amex 378282246310005", "card"},
		{"IBAN " + iban, "iban"},
		{"DE89370400440532013000", "iban"},
		{"call " + phoneN, "phone"},
		{"call +1 (555) 123-4567 now", "phone"},
		{"call (555) 123-4567", "phone"},
		{"call 555-123-4567", "phone"},
		{"ssn " + ssn, "ssn"},
		{"token " + secret, "secret"},
	} {
		redacted, kinds := Redact(c[0], nil)
		if !reflect.DeepEqual(kinds, []string{c[1]}) || !strings.Contains(redacted, "[REDACTED:") {
			t.Errorf("Redact(%q) = %q, %v; want kind %s", c[0], redacted, kinds, c[1])
		}
		if got := Kinds(c[0], nil); !reflect.DeepEqual(got, []string{c[1]}) {
			t.Errorf("Kinds(%q) = %v", c[0], got)
		}
	}
}

func TestLeftAlone(t *testing.T) {
	for _, text := range []string{
		"card 4111 1111 1111 1112",    // fails the Luhn check
		"GB82 WEST 1234 5698 7654 33", // fails mod 97
		"order 12345678901234567890",  // too long for a card
		"0000 0000 0000 0000",         // one digit repeated
		"pi is 3.14159265358979",
		"at 1798107292.4675386 seconds",
		"id 595c5dba-3927-41aa-a4c8-d40fd9e9fbe0",
		"on 2026-12-24 at 10:30",
		"version 1.2.3.4 of host 10.0.0.5", // an address is not looked for by default
		"ssn 000-12-3456", "ssn 666-12-3456", "ssn 123-00-4567",
		"the ratio a@b", // no domain
		"+1 23",         // too short for a phone number
		"nothing personal here at all",
		// Other scripts.
		"h\u00e9llo w\u00f6rld \ufb01ne", "\u30e6\u30fc\u30b6\u30fc", "a\u200db", "\u200b", "\u00bd of \u2460",
	} {
		if got, kinds := Redact(text, nil); got != text || len(kinds) != 0 {
			t.Errorf("Redact(%q) = %q, %v", text, got, kinds)
		}
	}
}

func TestEverythingInOneText(t *testing.T) {
	text := strings.Join(canaries, " | ")
	redacted, kinds := Redact(text, nil)
	slices.Sort(kinds)
	if want := []string{"card", "email", "iban", "phone", "secret", "ssn"}; !reflect.DeepEqual(kinds, want) {
		t.Errorf("kinds = %v", kinds)
	}
	for _, c := range canaries {
		if strings.Contains(redacted, c) {
			t.Errorf("%q is still in %q", c, redacted)
		}
	}
	if again, kinds := Redact(redacted, nil); again != redacted || len(kinds) != 0 {
		t.Errorf("redacting twice: %q, %v", again, kinds)
	}
}

func TestWhatSurroundsAValueStays(t *testing.T) {
	got, _ := Redact("Dear Sam, ("+email+"), thanks.", nil)
	if got != "Dear Sam, ([REDACTED:email]), thanks." {
		t.Error(got)
	}
}

// Full-width letters and characters that take no room read the same to a
// person, and must not pass or leave a part of the value behind.
func TestFoundHoweverItIsWritten(t *testing.T) {
	for _, c := range [][3]string{
		{"\uff2a\uff2f\uff28\uff2e\uff20example.com", "[REDACTED:email]", "email"},
		{"j\u200bohn@example.com", "[REDACTED:email]", "email"},
		{"to jo\u00adhn@exam\u200dple.com, ok", "to [REDACTED:email], ok", "email"},
		{"card \uff14\uff11\uff11\uff11 1111 1111 1111 end", "card [REDACTED:card] end", "card"},
		{"ssn 078\u200b-05-1120", "ssn [REDACTED:ssn]", "ssn"},
		{"\u200bjohn@example.com\u200b", "\u200b[REDACTED:email]\u200b", "email"},
		{"Zo\u00eb, \u00bd done: zoe@example.com", "Zo\u00eb, \u00bd done: [REDACTED:email]", "email"},
	} {
		got, kinds := Redact(c[0], nil)
		if got != c[1] || !reflect.DeepEqual(kinds, []string{c[2]}) {
			t.Errorf("Redact(%q) = %q, %v; want %q", c[0], got, kinds, c[1])
		}
		if again, kinds := Redact(got, nil); again != got || len(kinds) != 0 {
			t.Errorf("redacting %q again: %q, %v", got, again, kinds)
		}
	}
}

func TestFindingsSayWhere(t *testing.T) {
	text := "\u00e9 j\u200bohn@example.com \ufb01n"
	found := Scan(text, nil)
	if len(found) != 1 || text[found[0].Start:found[0].End] != "j\u200bohn@example.com" {
		t.Errorf("%+v", found)
	}

	text = "a " + email + " b " + card + " c"
	found = Scan(text, nil)
	if len(found) != 2 || found[0].Kind != "email" || text[found[0].Start:found[0].End] != email ||
		found[1].Kind != "card" || text[found[1].Start:found[1].End] != card {
		t.Errorf("%+v", found)
	}
}

func TestFindingsNeverOverlap(t *testing.T) {
	text := strings.Join([]string{card, iban, phoneN, ssn, email, "555-123-4567"}, " ")
	found := Scan(text, AllKinds())
	if len(found) < 6 {
		t.Errorf("found %d", len(found))
	}
	for i := 1; i < len(found); i++ {
		if found[i-1].End > found[i].Start {
			t.Errorf("%+v overlaps %+v", found[i-1], found[i])
		}
	}
}

func TestOnlyTheKindsAskedFor(t *testing.T) {
	got, kinds := Redact(email+" and "+card, []string{"card"})
	if got != email+" and [REDACTED:card]" || !reflect.DeepEqual(kinds, []string{"card"}) {
		t.Error(got, kinds)
	}
	got, kinds = Redact("key "+secret, []string{"email"})
	if got != "key "+secret || len(kinds) != 0 {
		t.Error(got, kinds)
	}
	if got, kinds = Redact(email, []string{}); got != email || len(kinds) != 0 {
		t.Error("no kinds asked for:", got, kinds)
	}
}

func TestAnAddressWhenAsked(t *testing.T) {
	got, kinds := Redact("host 10.0.0.5 up", []string{"ip"})
	if got != "host [REDACTED:ip] up" || !reflect.DeepEqual(kinds, []string{"ip"}) {
		t.Error(got, kinds)
	}
	if _, kinds := Redact("host 999.0.0.5 up", []string{"ip"}); len(kinds) != 0 {
		t.Error(kinds)
	}
	if !slices.Contains(AllKinds(), "ip") || slices.Contains(DefaultKinds(), "ip") {
		t.Error(AllKinds(), DefaultKinds())
	}
}

func TestKindsAreChecked(t *testing.T) {
	if got, err := CheckKinds(nil); err != nil || !reflect.DeepEqual(got, DefaultKinds()) {
		t.Error(got, err)
	}
	if got, err := CheckKinds([]string{"email", "email", "ip"}); err != nil || !reflect.DeepEqual(got, []string{"email", "ip"}) {
		t.Error(got, err)
	}
	if _, err := CheckKinds([]string{"emial"}); err == nil || !strings.Contains(err.Error(), "unknown PII kind(s): 'emial' (known: email, iban, card, ssn, phone, ip, secret)") {
		t.Error(err)
	}
	if _, err := CheckMode("on"); err == nil || !strings.Contains(err.Error(), "privacy must be one of: off, tag, redact — got 'on'") {
		t.Error(err)
	}
	for _, mode := range Modes {
		if got, err := CheckMode(mode); got != mode || err != nil {
			t.Error(mode, err)
		}
	}
}

func TestATimestampIsNotACard(t *testing.T) {
	passes := false
	for n := 1_766_500_000_000; n < 1_766_500_000_400; n++ {
		s := strconv.Itoa(n)
		passes = passes || luhn(s)
		if found := Scan(s, nil); len(found) != 0 {
			t.Errorf("%s: %+v", s, found)
		}
	}
	if !passes {
		t.Error("none passes the check digit, so this proves nothing")
	}
}

func TestDigitsOfAnyScript(t *testing.T) {
	for r, want := range map[rune]int{'7': 7, '\u0664': 4, '\u0969': 3, '\uff19': 9, 'x': -1, '\u00b2': -1} {
		if got := digit(r); got != want {
			t.Errorf("digit(%q) = %d, want %d", r, got, want)
		}
	}
}

func TestLongInputIsQuick(t *testing.T) {
	start := time.Now()
	Redact(strings.Repeat("1234 ", 20000)+strings.Repeat("a@", 5000)+strings.Repeat("+1 ", 5000), nil)
	Redact(strings.Repeat("4", 100000), nil)
	Redact(strings.Repeat("a", 50000)+"@b.co "+"a@b"+strings.Repeat(".c", 20000)+"_", nil)
	if d := time.Since(start); d > 20*time.Second {
		t.Errorf("took %v", d)
	}
}

// python_cases.json holds what the Python scanner makes of random splices of
// values, separators and characters written in other ways. Regenerate it from
// privacy.py when pii_patterns.json changes.
func TestSameAsPython(t *testing.T) {
	raw, err := os.ReadFile("testdata/python_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Text     string      `json:"text"`
		Kinds    []string    `json:"kinds"`
		Redacted string      `json:"redacted"`
		Found    []string    `json:"found"`
		Spans    [][2]string `json:"spans"`
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) < 1000 {
		t.Fatalf("only %d cases", len(cases))
	}
	for _, c := range cases {
		got, found := Redact(c.Text, c.Kinds)
		if got != c.Redacted || !reflect.DeepEqual(found, c.Found) {
			t.Errorf("Redact(%q, %v)\n got %q %v\nwant %q %v", c.Text, c.Kinds, got, found, c.Redacted, c.Found)
		}
		spans := [][2]string{}
		for _, f := range Scan(c.Text, c.Kinds) {
			spans = append(spans, [2]string{f.Kind, c.Text[f.Start:f.End]})
		}
		if !reflect.DeepEqual(spans, c.Spans) {
			t.Errorf("Scan(%q, %v)\n got %q\nwant %q", c.Text, c.Kinds, spans, c.Spans)
		}
	}
}
