//go:build unix

package transcripts

import "testing"

func TestHomeIsTheWorkstation(t *testing.T) {
	t.Setenv("HOME", "/home/someone/")
	for _, cwd := range []string{"/home/someone", "/home//someone/."} {
		if got := ProjectFromCWD(cwd); got != "workstation" {
			t.Errorf("ProjectFromCWD(%q) = %q", cwd, got)
		}
	}
}
