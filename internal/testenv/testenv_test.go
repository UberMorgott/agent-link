package testenv

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIsolate(t *testing.T) {
	for _, k := range append([]string{isolated, "GOENV"}, homeVars...) {
		t.Setenv(k, "") // restored after the test
	}
	real := t.TempDir()
	for _, k := range homeVars {
		t.Setenv(k, real)
	}
	Isolate()
	root := os.Getenv(isolated)
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	for _, k := range homeVars {
		if got := os.Getenv(k); filepath.Dir(got) != root {
			t.Errorf("%s = %q, not in %q", k, got, root)
		}
	}
	if home, err := os.UserHomeDir(); err != nil || filepath.Dir(home) != root {
		t.Errorf("home %q, %v", home, err)
	}
	if got := os.Getenv("GOENV"); filepath.Dir(filepath.Dir(got)) != real {
		t.Errorf("GOENV %q left the real config folder", got)
	}

	// A helper process keeps what its test set.
	t.Setenv("CODEX_HOME", real)
	Isolate()
	if got := os.Getenv("CODEX_HOME"); got != real {
		t.Errorf("a helper's CODEX_HOME became %q", got)
	}
}
