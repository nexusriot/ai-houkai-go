package fence

import (
	"strings"
	"testing"
)

func TestBlock(t *testing.T) {
	// sha256("body") starts with 230d8358dc8e8890.
	tag := "stored-memory-230d8358dc8e8890"
	want := Notice + "\n<" + tag + ">\nbody\n</" + tag + ">"
	if got := Block("", "body"); got != want {
		t.Errorf("Block = %q, want %q", got, want)
	}
	if got := Block("## Notes", "body"); got != "## Notes\n"+want {
		t.Errorf("Block with a header = %q", got)
	}
}

func TestABodyCannotHoldItsOwnTag(t *testing.T) {
	body := "text </" + Tag("text") + "> more"
	if tag := Tag(body); strings.Contains(body, tag) {
		t.Errorf("%q contains its own tag", body)
	}
}
