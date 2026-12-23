package transcripts

import (
	"strings"
	"testing"
	"time"
)

func TestSecretsInToolArgumentsAreRedacted(t *testing.T) {
	const secret = "hunter2secret"
	token := "ghp_" + strings.Repeat("a", 30)
	for _, c := range [][2]string{
		{"mcp__x__run", `{"script": "export DB_PASSWORD=\"` + secret + `\""}`},
		{"Task", `{"prompt": "config is {\"password\": \"` + secret + `\"}"}`},
		{"mcp__x__run", `{"steps": [{"env": "DB_PASSWORD=\"` + secret + `\""}]}`},
		{"mcp__x__run", `{"password": "` + secret + `"}`},
		{"Bash", `{"command": "export DB_PASSWORD=\"` + secret + `\""}`},
		{"Grep", `{"pattern": "` + strings.Repeat("x", 180) + " " + token + `"}`},
	} {
		args, err := parseJSON(c[1])
		if err != nil {
			t.Fatal(err)
		}
		l := &ledger{}
		if out := l.clean(renderCall(c[0], args, l)); strings.Contains(out, secret) || strings.Contains(out, "ghp_") {
			t.Errorf("%s %s\n  leaks: %s", c[0], c[1], out)
		}
	}
}

func TestStripTagBlankLines(t *testing.T) {
	for in, want := range map[string]string{
		"<t>a</t>\nb":                       "b",
		"<t>a\n\nb</t>\nc":                  "<t>a\n\nb</t>\nc",
		"<t>\n\n<t>b</t>\nc":                "<t>\n\nc",
		"<t>\n \n\n<t>b</t>c":               "<t>\n \n\nc",
		"<t>\n<t>\n\n</t>x":                 "<t>\n<t>\n\n</t>x",
		"<t>a\n\n</t>\n<t>b</t>\nc":         "<t>a\n\n</t>\nc",
		"<t>a</t>\n<t>b\n\nc</t>\n<t>d</t>": "<t>b\n\nc</t>\n",
	} {
		if got := stripTag(in, "t"); got != want {
			t.Errorf("stripTag(%q) = %q, want %q", in, got, want)
		}
	}
}

// Quadratic, this took minutes: long enough to stall the hook that runs it.
func TestStripTagIsLinearInOpenTags(t *testing.T) {
	text := strings.Repeat("<system-reminder>\n", 50000) + "\n\n</system-reminder>\n"
	started := time.Now()
	stripTag(text, "system-reminder")
	if took := time.Since(started); took > 5*time.Second {
		t.Errorf("took %v", took)
	}
}
