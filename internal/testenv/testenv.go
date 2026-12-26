// Package testenv keeps tests away from the real data of the person who runs
// them: Codex threads, Claude Code and Gemini homes, the app's settings.
package testenv

import (
	"os"
	"path/filepath"
)

// isolated is set for the test binary's own helper processes: they keep the
// environment their test gave them.
const isolated = "AGENTLINK_ISOLATED_HOME"

// homeVars locate the homes of the agents, the app and the person.
var homeVars = []string{"CODEX_HOME", "CODEX_SQLITE_HOME", "CLAUDE_CONFIG_DIR", "APPDATA", "XDG_CONFIG_HOME", "USERPROFILE", "HOME"}

// Isolate points every home at a new temporary folder; call it in TestMain
// before any test. exit removes the folder and ends the process with code.
func Isolate() (exit func(code int)) {
	if os.Getenv(isolated) != "" {
		return os.Exit
	}
	root, err := os.MkdirTemp("", "agentlink-test-home-")
	if err != nil {
		panic(err)
	}
	// Go's settings (go env -w) live in the config folder: a test that runs go
	// keeps them.
	if cfg, err := os.UserConfigDir(); err == nil && os.Getenv("GOENV") == "" {
		set("GOENV", filepath.Join(cfg, "go", "env"))
	}
	for _, k := range homeVars {
		dir := filepath.Join(root, k)
		if err := os.Mkdir(dir, 0o700); err != nil {
			panic(err)
		}
		set(k, dir)
	}
	set(isolated, root)
	return func(code int) {
		_ = os.RemoveAll(root)
		os.Exit(code)
	}
}

func set(k, v string) {
	if err := os.Setenv(k, v); err != nil {
		panic(err)
	}
}
