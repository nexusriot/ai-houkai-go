package hooks

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	pvEmail = "zq.canary+77@example.org"
	pvCard  = "4111 1111 1111 1111"
)

// kept is every byte the hook wrote: all below the test's directory but the
// transcript, which is the client's own file.
func (e *env) kept() []byte {
	e.t.Helper()
	var all bytes.Buffer
	err := filepath.WalkDir(e.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || path == e.transcript {
			return err
		}
		data, err := os.ReadFile(path)
		all.Write(data)
		all.WriteByte(0)
		return err
	})
	if err != nil {
		e.t.Fatal(err)
	}
	return all.Bytes()
}

func TestAQueuedCheckpointCarriesPlaceholders(t *testing.T) {
	for name, set := range map[string]func(e *env){
		"environment": func(*env) { t.Setenv("AI_HOUKAI_PRIVACY", "redact") },
		"config file": func(e *env) {
			e.write(filepath.Join(e.home, ".config", "ai_houkai", "config.toml"), "privacy = \"redact\"\n")
		},
		// When unsure, redact.
		"unusable value": func(*env) { t.Setenv("AI_HOUKAI_PRIVACY", "strict") },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			set(e)
			e.say(15, "mail "+pvEmail+" and charge "+pvCard+" step")
			e.quiet("stop")
			saved := e.checkpoints()
			if len(saved) != 1 || !strings.Contains(saved[0].Entry, "[REDACTED:email]") ||
				!strings.Contains(saved[0].Entry, "[REDACTED:card]") {
				t.Fatalf("%+v", saved)
			}
			kept := e.kept()
			if bytes.Contains(kept, []byte(pvEmail)) || bytes.Contains(kept, []byte(pvCard)) {
				t.Errorf("the value is kept: %s", kept)
			}
		})
	}
}

// A host without a transcript: the prompt goes into the state file.
func TestAKeptPromptCarriesPlaceholders(t *testing.T) {
	e := newEnv(t)
	t.Setenv("AI_HOUKAI_PRIVACY", "redact")
	e.cursor("beforeSubmitPrompt", map[string]any{"prompt": "write to " + pvEmail + " about " + pvCard})
	kept := e.kept()
	if !bytes.Contains(kept, []byte("[REDACTED:email]")) || bytes.Contains(kept, []byte(pvEmail)) ||
		bytes.Contains(kept, []byte(pvCard)) {
		t.Errorf("%s", kept)
	}
}

func TestWithoutTheTierThePromptIsKeptAsSaid(t *testing.T) {
	for _, mode := range []string{"", "off", "tag"} {
		e := newEnv(t)
		t.Setenv("AI_HOUKAI_PRIVACY", mode)
		e.say(15, "mail "+pvEmail+" step")
		e.quiet("stop")
		if saved := e.checkpoints(); len(saved) != 1 || !strings.Contains(saved[0].Entry, pvEmail) {
			t.Fatalf("%q: %+v", mode, saved)
		}
	}
}
