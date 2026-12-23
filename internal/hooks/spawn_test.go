package hooks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDrainCommand(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	beside := filepath.Join(filepath.Dir(exe), "houkai"+filepath.Ext(exe))
	if got := cliCommand(); got != filepath.Base(beside) {
		t.Errorf("with no CLI beside the hook = %q, want the one on PATH", got)
	}
	if err := os.WriteFile(beside, nil, 0o700); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(beside)
	cmd := drainCommand("/s", "c")
	if got := strings.Join(cmd.Args, " "); got != beside+" --store /s --collection c spool drain --wait 10" {
		t.Errorf("command = %q", got)
	}
}

func TestLoadConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.toml")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("AI_HOUKAI_CONFIG", path)
	write := func(text string) {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("[hooks]\nsave_interval = 3\n")
	if c, err := LoadConfig(); err != nil || c.SaveInterval != 3 || !c.Checkpoint {
		t.Errorf("config = %+v, %v", c, err)
	}
	for _, bad := range []string{"[hooks]\nsave_intervall = 3\n", "[hooks]\nsave_interval = \"3\"\n", "[hooks]\nsave_interval = 0\n"} {
		write(bad)
		if _, err := LoadConfig(); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}
