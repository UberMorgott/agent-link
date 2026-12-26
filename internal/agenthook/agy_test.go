package agenthook

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// agy's hooks file holds named sets: only agentlink's handlers in its own set
// are written, replaced and removed.
func TestInstallAgy(t *testing.T) {
	path := ProjectFile(t.TempDir(), Agy)
	if filepath.Base(filepath.Dir(path)) != ".agents" {
		t.Fatal(path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	foreign := `{"mine":{"Stop":[{"type":"command","command":"node x.js"}]},"agent-link":{"enabled":true,"Stop":[{"type":"command","command":"keep.exe"}]}}`
	if err := os.WriteFile(path, []byte(foreign), 0o600); err != nil {
		t.Fatal(err)
	}
	read := func() string {
		t.Helper()
		data, err := os.ReadFile(filepath.Clean(path))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(strings.Fields(string(data)), "")
	}
	before := read()
	for i, want := range []struct {
		exe     string
		changed bool
	}{{"C:/a b/agentlink.exe", true}, {"C:/a b/agentlink.exe", false}, {"C:/new/agentlink.exe", true}} {
		if changed, err := Install(path, Agy, want.exe); err != nil || changed != want.changed {
			t.Fatalf("install %d: %v %v", i, changed, err)
		}
	}
	got := read()
	if strings.Count(got, "hookagy") != 3 || strings.Contains(got, "C:/ab/") || !strings.Contains(got, `"mine":{"Stop":[{"type":"command","command":"nodex.js"}]}`) || !strings.Contains(got, "keep.exe") {
		t.Fatal(got)
	}
	if changed, err := Remove(path, Agy); err != nil || !changed || read() != before {
		t.Fatalf("remove: %v %v\n%s", changed, err, read())
	}
	if err := os.WriteFile(path, []byte(`{"agent-link":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(path, Agy, "a.exe"); err == nil {
		t.Fatal("a file of another shape was rewritten")
	}
}
