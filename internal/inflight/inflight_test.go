package inflight

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

func TestTheMarkerLastsAsLongAsTheLastWriter(t *testing.T) {
	m := Marker(filepath.Join(t.TempDir(), "store"), "docs")
	first, second := Begin(m), Begin(m)
	first()
	if !exists(m) {
		t.Error("one writer finishing removed the other's marker")
	}
	second()
	if exists(m) {
		t.Error("the marker outlived its writers")
	}
}

func TestAMarkerThatCannotBeWrittenIsIgnored(t *testing.T) {
	Begin(filepath.Join(t.TempDir(), "missing", "marker"))()
}

func TestAbandoned(t *testing.T) {
	store := filepath.Join(t.TempDir(), "store")
	m := Marker(store, "docs")
	base := m[:len(m)-len(filepath.Ext(m))]
	dead := base + ".999999999" // above the kernel's limit, so never running
	other := Marker(store, "other")
	for _, path := range []string{m, dead, base + ".notapid", base + ".",
		other[:len(other)-len(filepath.Ext(other))] + ".999999999"} {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := Abandoned(store, "docs"); !reflect.DeepEqual(got, []string{dead}) {
		t.Errorf("Abandoned = %v, want %v", got, []string{dead})
	}
}
