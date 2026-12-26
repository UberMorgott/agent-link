package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/UberMorgott/agent-link/internal/node"
)

// queueWaker records the sessions woken through their queue.
type queueWaker struct {
	mu    sync.Mutex
	woken []string
}

func (*queueWaker) Check(context.Context, bool) {}
func (*queueWaker) Ready() bool                 { return true }
func (w *queueWaker) Wake(_ context.Context, _, session, _ string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.woken = append(w.woken, session)
	return nil
}

func (w *queueWaker) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.woken)
}

func hookSession(t *testing.T, h *harness, req map[string]any) {
	t.Helper()
	if code, raw := h.do(t, http.MethodPost, "/sessions", jsonOf(t, req), nil); code != http.StatusOK {
		t.Fatalf("register %v: %d %s", req, code, raw)
	}
}

func joinAs(t *testing.T, h *harness, req map[string]any) joinResult {
	t.Helper()
	code, raw := h.do(t, http.MethodPost, "/join", jsonOf(t, req), nil)
	var got joinResult
	if err := json.Unmarshal([]byte(raw), &got); code != http.StatusOK || err != nil {
		t.Fatalf("join %v: %d %s", req, code, raw)
	}
	return got
}

func (h *harness) wantCode(t *testing.T, path string, body map[string]any, status int, code string) {
	t.Helper()
	if got, raw := h.do(t, http.MethodPost, path, jsonOf(t, body), nil); got != status || !strings.Contains(raw, `"`+code+`"`) {
		t.Fatalf("%s %v: %d %s, want %d %s", path, body, got, raw, status, code)
	}
}

// A session whose folder is a network project's joins the folder's shared
// local chat: every later heartbeat registers it in both, so the local chat's
// node wakes it when idle; after leave only its folder's context has it.
func TestJoinRegistersInEveryContext(t *testing.T) {
	w := &queueWaker{}
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher, a.Waker = &seatRunner{}, w })
	dir := repoDir(t)
	var network ProjectView
	if code, raw := h.api(t, http.MethodPost, "projects", map[string]any{"name": "Shared", "dir": dir}, &network); code != http.StatusOK {
		t.Fatalf("network project: %d %s", code, raw)
	}
	reg := map[string]any{"session_id": "t-1", "provider": "codex", "folder": dir, "wake": "queue"}
	hookSession(t, h, reg)
	me := map[string]any{"session_id": "t-1", "source": "codex"}
	in := joinAs(t, h, me)
	if in.Project == network.ID || in.Label != "Codex" || len(in.Participants) != 1 || !in.Participants[0].Self {
		t.Fatalf("joined %+v", in)
	}
	if again := joinAs(t, h, me); again.Seat != in.Seat || again.Chat != in.Chat {
		t.Fatalf("joined again %+v", again)
	}
	topic := joinAs(t, h, map[string]any{"session_id": "t-1", "source": "codex", "topic": "plan"})
	if topic.Project == in.Project || topic.Chat == in.Chat {
		t.Fatalf("topic %+v", topic)
	}
	for _, pid := range []string{in.Project, topic.Project} { // the heartbeats alone register it
		if err := h.app.projects[pid].n.EndSession("t-1"); err != nil {
			t.Fatal(err)
		}
	}
	reg["idle"] = true
	hookSession(t, h, reg)
	for _, pid := range []string{network.ID, in.Project, topic.Project} {
		if s, ok := h.app.projects[pid].n.SessionLive("t-1"); !ok || !s.Idle {
			t.Fatalf("not live in %s: %+v", pid, s)
		}
	}
	if code, raw := h.api(t, http.MethodPost, "projects/"+in.Project+"/send", map[string]any{"chat_id": in.Chat, "body": "hi", "ask_seats": []string{"all"}}, nil); code != http.StatusOK {
		t.Fatalf("send: %d %s", code, raw)
	}
	eventuallyApp(t, "the idle session's wake", func() bool { return w.count() == 1 })
	q := url.Values{"folder": {dir}, "session": {"t-1"}}
	if code, raw := h.do(t, http.MethodGet, "/unread?"+q.Encode(), "", nil); code != http.StatusOK || !strings.Contains(raw, in.Seat) {
		t.Fatalf("its hooks see: %d %s", code, raw)
	}
	if code, raw := h.do(t, http.MethodPost, "/leave", jsonOf(t, me), nil); code != http.StatusOK || !strings.Contains(raw, in.Project) || !strings.Contains(raw, topic.Project) {
		t.Fatalf("leave: %d %s", code, raw)
	}
	hookSession(t, h, reg)
	if _, ok := h.app.projects[network.ID].n.SessionLive("t-1"); !ok {
		t.Fatal("leaving ended the session")
	}
	if _, ok := h.app.projects[in.Project].n.SessionLive("t-1"); ok {
		t.Fatal("still registered in the chat it left")
	}
	h.wantCode(t, "/leave", me, http.StatusNotFound, "not_joined")
}

// Who may join: an open session itself, from a folder the node can tell.
func TestJoinRefused(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &seatRunner{} })
	dir, plain := repoDir(t), t.TempDir()
	h.wantCode(t, "/join", map[string]any{"folder": dir}, http.StatusBadRequest, "join_no_session")
	h.wantCode(t, "/join", map[string]any{"folder": dir, "session_id": "s", "source": "claude", "agent_id": "sub"}, http.StatusConflict, "join_subagent")
	h.wantCode(t, "/join", map[string]any{"folder": dir, "session_id": "s", "source": "claude", "seat": "seat-1"}, http.StatusConflict, "join_managed")
	h.wantCode(t, "/join", map[string]any{"session_id": "s", "source": "agy"}, http.StatusBadRequest, "session_folder")
	h.wantCode(t, "/join", map[string]any{"session_id": "s", "source": "claude", "folder": plain}, http.StatusBadRequest, "join_topic")
	if len(h.app.s.Bindings) != 0 {
		t.Fatalf("a refused join left %+v", h.app.s.Bindings)
	}
	a := joinAs(t, h, map[string]any{"session_id": "s", "source": "claude", "folder": plain, "topic": "x"})
	b := joinAs(t, h, map[string]any{"session_id": "conv", "source": "agy", "cwd": plain, "topic": "X"})
	if a.Chat != b.Chat || b.Label != "Gemini" || len(b.Participants) != 2 {
		t.Fatalf("shared topic %+v %+v", a, b)
	}
}

// discuss shared asks a joined session: its answer ends the wait, one out of
// contact queues with the reason, several are named; it asks from a session's
// folder when the call names none, and private discuss stays apart.
func TestDiscussSharedAsksJoined(t *testing.T) {
	runner := &seatRunner{}
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = runner })
	dir := repoDir(t)
	claude := joinAs(t, h, map[string]any{"session_id": "s-1", "source": "claude", "folder": dir})
	hookSession(t, h, map[string]any{"session_id": "conv", "provider": "agy", "folder": dir})
	joinAs(t, h, map[string]any{"session_id": "conv", "source": "agy"})
	ask := map[string]any{"provider": "claude", "body": "q", "session_id": "conv", "source": "agy", "shared": true}
	post := func() (int, discussResultAPI, string) {
		code, raw := h.do(t, http.MethodPost, "/discuss", jsonOf(t, ask), nil)
		var got discussResultAPI
		_ = json.Unmarshal([]byte(raw), &got)
		return code, got, raw
	}
	code, q, raw := post()
	if code != http.StatusOK || q.Seat != claude.Seat || q.Chat != claude.Chat || q.Queued {
		t.Fatalf("shared discuss: %d %s", code, raw)
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		_, _ = h.app.projects[q.Project].n.SendRequest(node.SendRequest{ChatID: q.Chat, Body: "a", ReplyTo: q.ID, SessionID: "s-1", AuthorKind: node.AuthorAgent})
	}()
	if code, raw := h.do(t, http.MethodGet, discussReplyPath(q, "5s"), "", nil); code != http.StatusOK || !strings.Contains(raw, `"body":"a"`) {
		t.Fatalf("answer: %d %s", code, raw)
	}
	joinAs(t, h, map[string]any{"session_id": "s-2", "source": "claude", "folder": dir})
	if code, _, raw := post(); code != http.StatusConflict || !strings.Contains(raw, "discuss_several") || !strings.Contains(raw, "Claude Code, Claude Code 2") {
		t.Fatalf("several joined: %d %s", code, raw)
	}
	n := h.app.projects[q.Project].n
	if err := n.RemoveSeat(n.JoinedSeat("s-2")); err != nil {
		t.Fatal(err)
	}
	if err := n.EndSession("s-1"); err != nil {
		t.Fatal(err)
	}
	if code, got, raw := post(); code != http.StatusOK || !got.Queued || !strings.Contains(raw, "out of contact") {
		t.Fatalf("out of contact: %d %s", code, raw)
	}
	runner.mu.Lock()
	ran := len(runner.specs)
	runner.mu.Unlock()
	if ran != 0 {
		t.Fatalf("a joined seat ran headless: %d turns", ran)
	}
	ask["shared"] = false
	if code, own, raw := post(); code != http.StatusOK || own.Project == q.Project {
		t.Fatalf("private discuss: %d %s", code, raw)
	}
	ask["session_id"] = "unknown"
	if code, _, raw := post(); code != http.StatusBadRequest || !strings.Contains(raw, "session_folder") {
		t.Fatalf("no folder known: %d %s", code, raw)
	}
}

// A Gemini session is live only where it joined: not in its folder's network
// project, whose messages it was never asked to read, and, after it left,
// nowhere. Its registration alone tells the join its folder.
func TestAgyLiveOnlyWhereJoined(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &seatRunner{} })
	dir := repoDir(t)
	reg := map[string]any{"session_id": "conv", "provider": "agy", "folder": dir, "model": "gemini-4-neon-high"}
	hookSession(t, h, reg) // no node runs yet
	var network ProjectView
	if code, raw := h.api(t, http.MethodPost, "projects", map[string]any{"name": "Shared", "dir": dir}, &network); code != http.StatusOK {
		t.Fatalf("network project: %d %s", code, raw)
	}
	hookSession(t, h, reg)
	live := func(pid string) bool {
		_, ok := h.app.projects[pid].n.SessionLive("conv")
		return ok
	}
	unread := func() string {
		t.Helper()
		q := url.Values{"folder": {dir}, "session": {"conv"}, "joined": {"1"}}
		code, raw := h.do(t, http.MethodGet, "/unread?"+q.Encode(), "", nil)
		if code != http.StatusOK {
			t.Fatalf("unread: %d %s", code, raw)
		}
		return raw
	}
	if live(network.ID) || strings.Contains(unread(), `"id"`) {
		t.Fatal("registered before it joined")
	}
	me := map[string]any{"session_id": "conv", "source": "agy"}
	in := joinAs(t, h, me)
	if in.Label != "Gemini" || live(network.ID) || !live(in.Project) {
		t.Fatalf("joined %+v", in)
	}
	if code, raw := h.api(t, http.MethodPost, "projects/"+in.Project+"/send", map[string]any{"chat_id": in.Chat, "body": "hi", "ask_seats": []string{"all"}}, nil); code != http.StatusOK {
		t.Fatalf("send: %d %s", code, raw)
	}
	if raw := unread(); !strings.Contains(raw, `"project":"`+in.Project+`"`) {
		t.Fatalf("its hook sees %s", raw)
	}
	if code, raw := h.do(t, http.MethodPost, "/leave", jsonOf(t, me), nil); code != http.StatusOK {
		t.Fatalf("leave: %d %s", code, raw)
	}
	hookSession(t, h, reg)
	if live(in.Project) || live(network.ID) {
		t.Fatal("live after it left")
	}
}
