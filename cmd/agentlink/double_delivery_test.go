package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/UberMorgott/agent-link/internal/app"
	"github.com/UberMorgott/agent-link/internal/node"
)

// answeringSeat runs every seat turn as an agent that answers at once.
type answeringSeat struct{}

func (answeringSeat) Launch(context.Context, node.LaunchSpec) error { return nil }
func (answeringSeat) Direct(string) bool                            { return true }
func (answeringSeat) Run(_ context.Context, spec node.LaunchSpec, started func(string)) error {
	started("seat-thread")
	spec.Answer("the seat's answer")
	return nil
}

// A session registered only in its folder's network project is woken by its
// waiter with a seat's reply in the private chat beside it. That context's
// lease sweep leaves the wake alone while the session lives in the other one,
// so the turn's hooks acknowledge the reply by its proof and never show it
// again; the wake of a session that ended is released and delivered again.
func TestWaiterWakeInOtherContextIsDeliveredOnce(t *testing.T) {
	t.Setenv(envInboxSocket, "")
	t.Setenv(envInboxToken, "")
	a, err := app.New(filepath.Join(t.TempDir(), "config.json"), nil)
	if err != nil {
		t.Fatal(err)
	}
	a.SetAutostart, a.AutostartState, a.Discovery, a.Launcher = func(bool) error { return nil }, nil, false, answeringSeat{}
	srv := httptest.NewServer(a.Handler())
	t.Cleanup(func() { srv.Close(); a.Stop() })
	token := ""
	call := func(method, path string, body, out any) string {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+path, bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(app.TokenHeader, token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		data, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, data)
		}
		if out != nil {
			if err := json.Unmarshal(data, out); err != nil {
				t.Fatalf("%s %s: %v in %s", method, path, err, data)
			}
		}
		return string(data)
	}
	m := regexp.MustCompile(`name="agentlink-token" content="([^"]+)"`).FindStringSubmatch(call(http.MethodGet, "/ui/settings", nil, nil))
	if m == nil {
		t.Fatal("no token in the settings page")
	}
	token = m[1]
	call(http.MethodPost, "/ui/api/settings", map[string]any{"node": "alice", "listen": "127.0.0.1:0", "handler": "none"}, nil)
	folder := t.TempDir()
	call(http.MethodPost, "/ui/api/projects", map[string]any{"name": "Shared", "dir": folder}, nil)

	env := hookEnv{api: strings.TrimPrefix(srv.URL, "http://"), dir: t.TempDir(), now: time.Now}
	hook := func(sid, event string, extra ...string) string {
		t.Helper()
		var out bytes.Buffer
		c := hookCase{sid: sid, folder: folder}
		if err := hookRun(hookClaude, event, strings.NewReader(c.input(event, extra...)), &out, env); err != nil {
			t.Fatalf("hook %s of %s: %v", event, sid, err)
		}
		return out.String()
	}
	project, chat := "", ""
	wake := map[string]string{} // session -> what its waiter woke it with
	for _, sid := range []string{"s-prompt", "s-tool", "s-gone"} {
		hook(sid, evSessionStart)
		hook(sid, evStop) // idle now
		var asked struct {
			Project string `json:"project"`
			Chat    string `json:"chat"`
		}
		call(http.MethodPost, "/discuss", map[string]any{"folder": folder, "provider": node.ProviderCodex, "body": "question of " + sid,
			"chat": chat, "session_id": sid, "source": node.ProviderClaude, "async": true}, &asked)
		if asked.Project == "" || asked.Chat == "" || (chat != "" && (project != asked.Project || chat != asked.Chat)) {
			t.Fatal("expected the same private chat for all three sessions")
		}
		project, chat = asked.Project, asked.Chat
		var errw bytes.Buffer
		c := hookCase{sid: sid, folder: folder}
		o := waitOpts{poll: 10 * time.Millisecond, heartbeat: time.Hour, life: 30 * time.Second, busyFor: time.Hour}
		if code := hookWait(hookClaude, strings.NewReader(c.input(evStop)), &errw, env, o); code != 2 || !strings.Contains(errw.String(), "the seat's answer") {
			t.Fatalf("waiter of %s: code %d stderr %q", sid, code, errw.String())
		}
		wake[sid] = errw.String()
	}
	if raw := call(http.MethodGet, "/sessions", nil, nil); project == "" || strings.Contains(raw, `"project":"`+project+`"`) || !strings.Contains(raw, "s-prompt") {
		t.Fatalf("the asking sessions are registered in the private chat's context: %s", raw)
	}
	unread := func(sid string) (page node.UnreadPage) {
		t.Helper()
		call(http.MethodGet, "/unread?"+url.Values{"folder": {folder}, "session": {sid}}.Encode(), nil, &page)
		return page
	}
	hook("s-gone", evSessionEnd)
	// The wake loop sweeps every 2 seconds; once it released the ended
	// session's wake it judged the live ones' too.
	for deadline := time.Now().Add(30 * time.Second); len(unread("s-gone").Woken) != 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the ended session's wake was not released: %+v", unread("s-gone"))
		}
	}

	transcript := filepath.Join(t.TempDir(), "t.jsonl")
	if err := os.WriteFile(transcript, []byte(mustJSON(map[string]any{"type": "user", "message": map[string]string{"content": wake["s-tool"]}})), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ sid, event, extra string }{
		{"s-prompt", evPrompt, `,"prompt":` + string(mustJSON(wake["s-prompt"]))},
		{"s-tool", evPostTool, `,"tool_name":"Read","transcript_path":` + strconv.Quote(transcript)},
	} {
		if out := hook(c.sid, c.event, c.extra); strings.Contains(out, "the seat's answer") {
			t.Errorf("%s of %s delivered the reply again: %s", c.event, c.sid, out)
		}
		if p := unread(c.sid); p.Total != 0 || len(p.Woken) != 0 {
			t.Errorf("%s of %s left the reply unread: %+v", c.event, c.sid, p)
		}
		if out := hook(c.sid, evPostTool, `,"tool_name":"Read"`); strings.Contains(out, "the seat's answer") {
			t.Errorf("the next event of %s delivered the reply again: %s", c.sid, out)
		}
	}
	if out := hook("s-gone", evSessionStart) + hook("s-gone", evPrompt, `,"prompt":"go on"`); !strings.Contains(out, "the seat's answer") {
		t.Errorf("the released reply was not delivered to the resumed session: %s", out)
	}
}
