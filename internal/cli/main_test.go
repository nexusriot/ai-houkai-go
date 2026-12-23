package cli

import (
	"fmt"
	"os"
	"strings"
	"testing"
)

// TestMain gives the tests a home of their own: the defaults of every command
// point into the home directory, where the developer keeps real memories.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "houkai-cli-test-*")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Setenv("HOME", home)
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "AI_HOUKAI_") {
			os.Unsetenv(name)
		}
	}
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}
