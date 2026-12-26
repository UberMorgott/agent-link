package app

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/UberMorgott/agent-link/internal/node"
	"github.com/UberMorgott/agent-link/internal/settings"
)

// offPathFinder sees no agent on PATH and codex at the npm location under appdata.
func offPathFinder(appdata string) settings.Finder {
	return settings.Finder{
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
		Stat:     os.Stat,
		Getenv: func(k string) string {
			if k == "APPDATA" {
				return appdata
			}
			return ""
		},
	}
}

func codexJSON(t *testing.T, agentPath string) string {
	t.Helper()
	b, _ := json.Marshal(map[string]any{
		"node": "alice", "code": "ABC123", "listen": "127.0.0.1:0", "handler": "codex",
		"work_dir": t.TempDir(), "agent_path": agentPath,
	})
	return string(b)
}

func TestSaveDiscoversAgentOffPath(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // Validate's own PATH check must not find the real codex
	appdata := t.TempDir()
	h := newHarness(t, func(a *App) { a.Agents = offPathFinder(appdata) })

	code, body := h.do(t, http.MethodPost, "/ui/api/settings", codexJSON(t, ""), h.tokenHdr())
	var r saveResult
	_ = json.Unmarshal([]byte(body), &r)
	if code != http.StatusBadRequest || r.Error != msg("error.handler_missing", nil) {
		t.Fatalf("nothing installed: %d %s", code, body)
	}

	exe := filepath.Join(appdata, `npm\codex.cmd`)
	if err := os.MkdirAll(filepath.Dir(exe), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, []byte("@echo off\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, body = h.do(t, http.MethodPost, "/ui/api/settings", codexJSON(t, ""), h.tokenHdr())
	r = saveResult{}
	_ = json.Unmarshal([]byte(body), &r)
	if code != http.StatusOK || !r.Saved || r.Found != msg("settings.agent.found", map[string]string{"kind": msg("agent_kind.npm", nil), "path": exe}) {
		t.Fatalf("discovered: %d %s", code, body)
	}
	if s, _, _ := settings.Load(h.path); s.AgentPath != exe {
		t.Fatalf("agent path stored as %q", s.AgentPath)
	}
	if c, _ := h.app.Settings().Command(); c.Name != exe {
		t.Fatalf("worker command %q", c.Name)
	}

	// A path the user chose is kept as is and nothing is searched.
	chosen := filepath.Join(t.TempDir(), "codex.exe")
	if err := os.WriteFile(chosen, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	code, body = h.do(t, http.MethodPost, "/ui/api/settings", codexJSON(t, chosen), h.tokenHdr())
	r = saveResult{}
	_ = json.Unmarshal([]byte(body), &r)
	if code != http.StatusOK || r.Found != "" || h.app.Settings().AgentPath != chosen {
		t.Fatalf("chosen: %d %s", code, body)
	}
	// A chosen path that has disappeared is looked for again on save.
	code, body = h.do(t, http.MethodPost, "/ui/api/settings", codexJSON(t, chosen+".gone"), h.tokenHdr())
	r = saveResult{}
	_ = json.Unmarshal([]byte(body), &r)
	if code != http.StatusOK || h.app.Settings().AgentPath != exe {
		t.Fatalf("gone, rediscovered: %d %s", code, body)
	}
	// Gone and nothing installed any more: the path is refused.
	if err := os.Remove(exe); err != nil {
		t.Fatal(err)
	}
	code, body = h.do(t, http.MethodPost, "/ui/api/settings", codexJSON(t, chosen+".gone"), h.tokenHdr())
	r = saveResult{}
	_ = json.Unmarshal([]byte(body), &r)
	if code != http.StatusBadRequest || r.Error != msg("error.agent_path", nil) {
		t.Fatalf("gone: %d %s", code, body)
	}
}

// A job whose saved agent path has disappeared (an app update moved its
// versioned folder) runs the program found again and saves its path.
func TestJobRediscoversMovedAgent(t *testing.T) {
	appdata := t.TempDir()
	h := newHarness(t, func(a *App) { a.Agents = offPathFinder(appdata) })
	old := filepath.Join(t.TempDir(), "codex.exe")
	s := settings.Settings{Node: "alice", Handler: "codex", WorkDir: t.TempDir(), AgentPath: old}
	if err := os.WriteFile(old, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := settings.Save(h.path, s); err != nil {
		t.Fatal(err)
	}
	h.app.mu.Lock()
	h.app.s, h.app.configured = s, true
	h.app.mu.Unlock()
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(appdata, `npm\codex.cmd`)
	if err := os.MkdirAll(filepath.Dir(moved), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(moved, []byte("@exit /b 3\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd, _ := s.Command()
	if got := h.app.agentCommand(cmd, "codex", true)(); got.Name != moved {
		t.Fatalf("job runs %q, want the rediscovered %s", got.Name, moved)
	}
	h.app.saves.Wait()
	if got, _, _ := settings.Load(h.path); got.AgentPath != moved || h.app.Settings().AgentPath != moved {
		t.Fatalf("saved %q, in memory %q, want %q", got.AgentPath, h.app.Settings().AgentPath, moved)
	}
}

func TestProgramPathSelfHealsStaleProvider(t *testing.T) {
	appdata := t.TempDir()
	onPath := map[string]string{}
	h := newHarness(t, func(a *App) {
		f := offPathFinder(appdata) // Version == nil: Discover accepts existing files
		f.LookPath = func(name string) (string, error) {
			if p := onPath[name]; p != "" {
				return p, nil
			}
			return "", errors.New("not found")
		}
		a.Agents = f
	})
	codex := filepath.Join(t.TempDir(), "codex.exe")
	if err := os.WriteFile(codex, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	staleClaude := filepath.Join(t.TempDir(), "old-claude.exe")
	s := settings.Settings{Node: "alice", Handler: "codex", WorkDir: t.TempDir(), CodexPath: codex, AgentPath: codex, ClaudePath: staleClaude}
	if err := settings.SaveState(h.path, s); err != nil {
		t.Fatal(err)
	}
	h.app.mu.Lock()
	h.app.s, h.app.configured = s, true
	h.app.mu.Unlock()

	moved := filepath.Join(appdata, `npm\claude.cmd`)
	if err := os.MkdirAll(filepath.Dir(moved), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(moved, []byte("@echo off\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := h.app.ProgramPath("claude"); got != moved {
		t.Fatalf("moved binary (Version == nil): ProgramPath = %q, want %q", got, moved)
	}
	if saved, _, _ := settings.Load(h.path); saved.ClaudePath != moved || h.app.Settings().ClaudePath != moved {
		t.Fatalf("moved binary persisted as %q (mem %q), want %q", saved.ClaudePath, h.app.Settings().ClaudePath, moved)
	}

	// Moved onto PATH: old path disappears, ProgramPath returns PATH binary and clears ClaudePath.
	if err := os.Remove(moved); err != nil {
		t.Fatal(err)
	}
	claudeOnPath := filepath.Join(t.TempDir(), "claude.exe")
	if err := os.WriteFile(claudeOnPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	onPath["claude"] = claudeOnPath
	if got := h.app.ProgramPath("claude"); got != claudeOnPath {
		t.Fatalf("moved to PATH: ProgramPath = %q, want %q", got, claudeOnPath)
	}
	if saved, _, _ := settings.Load(h.path); saved.ClaudePath != "" || h.app.Settings().ClaudePath != "" {
		t.Fatalf("moved to PATH persisted as %q (mem %q), want empty", saved.ClaudePath, h.app.Settings().ClaudePath)
	}

	// Handler CodexPath moves onto PATH while legacy AgentPath also held the old path:
	// both CodexPath and AgentPath are cleared so ProgramPath never resurrects the stale AgentPath.
	if err := os.Remove(codex); err != nil {
		t.Fatal(err)
	}
	codexOnPath := filepath.Join(t.TempDir(), "codex-on-path.exe")
	if err := os.WriteFile(codexOnPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	onPath["codex"] = codexOnPath
	if got := h.app.ProgramPath("codex"); got != codexOnPath {
		t.Fatalf("codex moved to PATH: ProgramPath = %q, want %q", got, codexOnPath)
	}
	if saved, _, _ := settings.Load(h.path); saved.CodexPath != "" || saved.AgentPath != "" || h.app.Settings().ProgramPath("codex") != "" {
		t.Fatalf("stale AgentPath resurrected: saved=(codex=%q agent=%q) mem=%q", saved.CodexPath, saved.AgentPath, h.app.Settings().ProgramPath("codex"))
	}
}

func TestApplyClearsUnchangedStaleNonHandlerPath(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	appdata := t.TempDir()
	h := newHarness(t, func(a *App) { a.Agents = offPathFinder(appdata) })
	codex := filepath.Join(t.TempDir(), "codex.exe")
	if err := os.WriteFile(codex, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	staleClaude := filepath.Join(t.TempDir(), "gone-claude.exe")
	initial := settings.Settings{
		Node: "alice", Listen: "127.0.0.1:0", Code: "ABC123",
		Handler: "codex", WorkDir: t.TempDir(), CodexPath: codex, ClaudePath: staleClaude,
	}
	if err := settings.SaveState(h.path, initial); err != nil {
		t.Fatal(err)
	}
	h.app.mu.Lock()
	h.app.s, h.app.configured = initial, true
	h.app.mu.Unlock()

	// Unchanged stale non-handler ClaudePath is cleared on unrelated save.
	if _, err := h.app.Apply(t.Context(), initial); err != nil {
		t.Fatalf("Apply with unchanged stale non-handler ClaudePath: %v", err)
	}
	if saved, _, _ := settings.Load(h.path); saved.ClaudePath != "" || h.app.Settings().ClaudePath != "" {
		t.Fatalf("stale ClaudePath not cleared: saved=%q mem=%q", saved.ClaudePath, h.app.Settings().ClaudePath)
	}

	// Explicitly changed invalid ClaudePath still fails validation.
	changed := h.app.Settings()
	changed.ClaudePath = filepath.Join(t.TempDir(), "explicit-missing-claude.exe")
	var pr *settings.Problem
	if _, err := h.app.Apply(t.Context(), changed); !errors.As(err, &pr) || pr.Key != "claude_path" {
		t.Fatalf("Apply with explicitly changed missing ClaudePath = %v, want claude_path", err)
	}
}

func TestFindAgent(t *testing.T) {
	appdata := t.TempDir()
	h := newHarness(t, func(a *App) { a.Agents = offPathFinder(appdata) })
	find := func() agentInfo {
		code, body := h.do(t, http.MethodPost, "/ui/api/find-agent", `{"handler":"codex"}`, h.tokenHdr())
		var got agentInfo
		_ = json.Unmarshal([]byte(body), &got)
		if code != http.StatusOK {
			t.Fatalf("find-agent: %d %s", code, body)
		}
		return got
	}
	if got := find(); got.Source != settings.AgentMissing || got.Text != msg("settings.agent.not_found", nil) {
		t.Fatalf("nothing installed: %+v", got)
	}
	exe := filepath.Join(appdata, `npm\codex.cmd`)
	if err := os.MkdirAll(filepath.Dir(exe), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	want := agentInfo{exe, settings.AgentFromSetting, msg("settings.agent.found", map[string]string{"kind": msg("agent_kind.npm", nil), "path": exe})}
	if got := find(); got != want {
		t.Fatalf("found: %+v, want %+v", got, want)
	}
	// The line under «Кто отвечает» names the install kind of a known location too.
	code, body := h.do(t, http.MethodPost, "/ui/api/agent", `{"handler":"codex","agent_path":`+jsonString(exe)+`}`, h.tokenHdr())
	var info agentInfo
	_ = json.Unmarshal([]byte(body), &info)
	if code != http.StatusOK || info != want {
		t.Fatalf("agent info: %d %+v", code, info)
	}
	if code, _ := h.do(t, http.MethodPost, "/ui/api/find-agent", `{"handler":"codex"}`, nil); code != http.StatusForbidden {
		t.Fatalf("no token: %d", code)
	}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestAgentInfo(t *testing.T) {
	onPath := filepath.Join(t.TempDir(), "claude.exe")
	chosen := filepath.Join(t.TempDir(), "codex.cmd")
	if err := os.WriteFile(chosen, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h := newHarness(t, func(a *App) {
		a.Agents = settings.Finder{
			LookPath: func(name string) (string, error) {
				if name == "claude" {
					return onPath, nil
				}
				return "", errors.New("not found")
			},
			Stat: os.Stat, Getenv: func(string) string { return "" },
		}
	})
	cases := []struct {
		handler, agentPath string
		want               agentInfo
	}{
		{"none", "", agentInfo{}},
		{"claude", "", agentInfo{onPath, settings.AgentFromPath, msg("settings.agent.from_path", map[string]string{"path": onPath})}},
		{"codex", chosen, agentInfo{chosen, settings.AgentFromSetting, msg("settings.agent.from_setting", map[string]string{"path": chosen})}},
		{"codex", chosen + "x", agentInfo{chosen + "x", settings.AgentMissing, msg("settings.agent.gone", map[string]string{"path": chosen + "x"})}},
		{"codex", "", agentInfo{"", settings.AgentMissing, msg("settings.agent.missing", nil)}},
	}
	for _, c := range cases {
		b, _ := json.Marshal(map[string]string{"handler": c.handler, "agent_path": c.agentPath})
		code, body := h.do(t, http.MethodPost, "/ui/api/agent", string(b), h.tokenHdr())
		var got agentInfo
		_ = json.Unmarshal([]byte(body), &got)
		if code != http.StatusOK || got != c.want {
			t.Errorf("%s %q: %d %+v, want %+v", c.handler, c.agentPath, code, got, c.want)
		}
	}
	if code, _ := h.do(t, http.MethodPost, "/ui/api/agent", `{"handler":"codex"}`, nil); code != http.StatusForbidden {
		t.Fatalf("no token: %d", code)
	}
}

func pickFileHarness(t *testing.T, pick func(start, title, name, spec string) (string, error)) *harness {
	t.Helper()
	return newHarness(t, func(a *App) { a.PickFile = pick })
}

func TestPickAgentGuard(t *testing.T) {
	called := false
	h := pickFileHarness(t, func(string, string, string, string) (string, error) { called = true; return `C:\x.exe`, nil })
	for name, hdr := range map[string]map[string]string{
		"no token":     nil,
		"wrong token":  {TokenHeader: "nope"},
		"cross origin": {TokenHeader: h.app.token, "Origin": "http://evil.example"},
		"cross site":   {TokenHeader: h.app.token, "Sec-Fetch-Site": "cross-site"},
	} {
		if code, _ := h.do(t, http.MethodPost, "/ui/api/pick-agent", `{}`, hdr); code != http.StatusForbidden {
			t.Errorf("%s: status %d, want 403", name, code)
		}
	}
	if code, _ := h.do(t, http.MethodGet, "/ui/api/pick-agent", "", h.tokenHdr()); code != http.StatusMethodNotAllowed {
		t.Errorf("GET: status %d, want 405", code)
	}
	if called {
		t.Fatal("dialog opened for a rejected request")
	}
}

func TestPickAgentReturnsProgram(t *testing.T) {
	var got [4]string
	h := pickFileHarness(t, func(start, title, name, spec string) (string, error) {
		got = [4]string{start, title, name, spec}
		return `C:\Users\n\AppData\Roaming\npm\codex.cmd`, nil
	})
	code, body := h.do(t, http.MethodPost, "/ui/api/pick-agent", `{"start":" C:\\tools\\codex.exe "}`, h.tokenHdr())
	if code != http.StatusOK || decodePick(t, body).Path != `C:\Users\n\AppData\Roaming\npm\codex.cmd` {
		t.Fatalf("pick: %d %s", code, body)
	}
	want := [4]string{filepath.Dir(`C:\tools\codex.exe`), msg("settings.agent.pick_title", nil), msg("settings.agent.filter", nil), "*.exe;*.cmd;*.bat"}
	if got != want {
		t.Fatalf("dialog args %q, want %q", got, want)
	}
}

func TestPickAgentCancelAndFailures(t *testing.T) {
	h := pickFileHarness(t, func(string, string, string, string) (string, error) { return "", ErrPickCancelled })
	code, body := h.do(t, http.MethodPost, "/ui/api/pick-agent", `{}`, h.tokenHdr())
	if r := decodePick(t, body); code != http.StatusOK || !r.Cancelled || r.Message != msg("settings.agent.cancelled", nil) {
		t.Fatalf("cancel: %d %s", code, body)
	}
	for _, c := range []struct {
		pick func(string, string, string, string) (string, error)
		code int
		key  string
	}{
		{nil, http.StatusNotImplemented, "error.pick_agent_unsupported"},
		{func(string, string, string, string) (string, error) { return "", ErrPickUnsupported }, http.StatusNotImplemented, "error.pick_agent_unsupported"},
		{func(string, string, string, string) (string, error) { return "", errors.New("COM broke") }, http.StatusInternalServerError, "error.pick_agent"},
	} {
		h := pickFileHarness(t, c.pick)
		code, body := h.do(t, http.MethodPost, "/ui/api/pick-agent", `{}`, h.tokenHdr())
		var e map[string]string
		_ = json.Unmarshal([]byte(body), &e)
		if code != c.code || e["error"] != msg(c.key, nil) {
			t.Errorf("%s: %d %s", c.key, code, body)
		}
	}
}

// The folder and the program dialogs share the one-at-a-time guard.
func TestPickAgentBusyWhileFolderDialogOpen(t *testing.T) {
	opened, release := make(chan struct{}), make(chan struct{})
	h := newHarness(t, func(a *App) {
		a.PickFolder = func(string, string) (string, error) { opened <- struct{}{}; <-release; return `C:\p`, nil }
		a.PickFile = func(string, string, string, string) (string, error) { return `C:\x.exe`, nil }
	})
	done := make(chan int, 1)
	go func() {
		code, _ := h.do(t, http.MethodPost, "/ui/api/pick-folder", `{}`, h.tokenHdr())
		done <- code
	}()
	<-opened
	code, body := h.do(t, http.MethodPost, "/ui/api/pick-agent", `{}`, h.tokenHdr())
	if code != http.StatusConflict || !strings.Contains(body, jsonText(msg("error.pick_busy", nil))) {
		t.Fatalf("program dialog during folder dialog: %d %s", code, body)
	}
	close(release)
	if c := <-done; c != http.StatusOK {
		t.Fatalf("folder dialog: %d", c)
	}
	if code, _ := h.do(t, http.MethodPost, "/ui/api/pick-agent", `{}`, h.tokenHdr()); code != http.StatusOK {
		t.Fatalf("after close: %d", code)
	}
}

func jsonText(s string) string {
	b, _ := json.Marshal(s)
	return strings.Trim(string(b), `"`)
}

// Gemini found off PATH is run from there and never saved as another agent's
// program (it has no path setting).
func TestProgramPathOfGeminiTouchesNoSetting(t *testing.T) {
	local := t.TempDir()
	agy := filepath.Join(local, `agy\bin\agy.exe`)
	if err := os.MkdirAll(filepath.Dir(agy), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agy, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h := projectsHarness(t, "alice", "", func(a *App) {
		a.Agents = settings.Finder{Stat: os.Stat, LookPath: func(string) (string, error) { return "", os.ErrNotExist },
			Getenv: func(k string) string {
				if k == "LOCALAPPDATA" {
					return local
				}
				return ""
			}}
	})
	before := jsonOf(t, h.app.Settings())
	if got := h.app.ProgramPath(node.ProviderAgy); got != agy {
		t.Fatalf("ProgramPath = %q, want %q", got, agy)
	}
	if after := jsonOf(t, h.app.Settings()); after != before {
		t.Fatalf("settings changed: %s -> %s", before, after)
	}
}
