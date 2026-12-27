package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/UberMorgott/agent-link/internal/config"
	"github.com/UberMorgott/agent-link/internal/node"
	"github.com/UberMorgott/agent-link/internal/settings"
)

// repoDir is a new folder inside a git work tree: a project folder.
func repoDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

type localChatResult struct {
	discussResultAPI
	Scope     string    `json:"scope"`
	Topic     string    `json:"topic"`
	ExpiresAt time.Time `json:"expires_at"`
}

func discussIn(t *testing.T, h *harness, req map[string]any) localChatResult {
	t.Helper()
	req["provider"], req["body"] = node.ProviderCodex, "question"
	if req["session_id"] != nil {
		req["source"] = node.ProviderClaude
	}
	code, raw := h.do(t, http.MethodPost, "/discuss", jsonOf(t, req), nil)
	if code != http.StatusOK {
		t.Fatalf("discuss %v: %d %s", req, code, raw)
	}
	var got localChatResult
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestDiscussTemporaryAndTopicChatsBesideProjectChat(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &seatRunner{} })
	dir := repoDir(t)
	var network ProjectView
	if code, raw := h.api(t, http.MethodPost, "projects", map[string]any{"name": "Shared", "dir": dir}, &network); code != http.StatusOK {
		t.Fatalf("network project: %d %s", code, raw)
	}
	project := discussIn(t, h, map[string]any{"folder": dir})
	temp := discussIn(t, h, map[string]any{"folder": dir, "temporary": true, "session_id": "s1"})
	if project.Scope != ChatScopeProject || temp.Scope != ChatScopeProjectTemporary || temp.ExpiresAt.IsZero() ||
		temp.Chat == project.Chat || temp.Project == project.Project {
		t.Fatalf("temporary chat: %+v project chat: %+v", temp, project)
	}
	if again := discussIn(t, h, map[string]any{"folder": dir, "chat": temp.Chat, "session_id": "s2"}); again.Chat != temp.Chat || again.Project != temp.Project {
		t.Fatalf("temporary chat not continued by id: %+v", again)
	}
	if other := discussIn(t, h, map[string]any{"folder": dir, "temporary": true}); other.Chat == temp.Chat {
		t.Fatal("temporary did not start a new chat")
	}
	if again := discussIn(t, h, map[string]any{"folder": filepath.Join(dir, ".")}); again.Chat != project.Chat {
		t.Fatalf("default discuss left the project chat: %+v", again)
	}
	topic := discussIn(t, h, map[string]any{"folder": dir, "topic": "Design"})
	if again := discussIn(t, h, map[string]any{"folder": dir, "topic": "design"}); topic.Scope != ChatScopeProject ||
		topic.Topic != "Design" || time.Until(topic.ExpiresAt) < TempChatIdle || topic.Chat == project.Chat || again.Chat != topic.Chat {
		t.Fatalf("topic chat: %+v again %+v", topic, again)
	}
	code, raw := h.do(t, http.MethodPost, "/discuss", jsonOf(t, map[string]any{"folder": dir, "provider": node.ProviderCodex,
		"body": "x", "chat": "0123456789abcdef0123456789abcdef"}), nil)
	if code != http.StatusNotFound {
		t.Fatalf("unknown chat: %d %s", code, raw)
	}
	s, _, err := settings.Load(h.app.path)
	if err != nil {
		t.Fatal(err)
	}
	if i := h.app.bindingIndex(temp.Project); i < 0 || s.Bindings[i].Chat == nil || s.Bindings[i].Chat.Project != project.Project ||
		s.Bindings[i].Dir != "" || len(s.Bindings[i].Chat.Sessions) != 2 {
		t.Fatalf("temporary binding: %+v", s.Bindings)
	}
	if got, err := route(h.app.routeContexts(), selector{folder: dir}); err != nil || got.id != network.ID {
		t.Fatalf("folder routing changed: %+v, %v", got, err)
	}
	if chats, err := h.app.projects[network.ID].n.Chats(false, false); err != nil || len(chats) != 0 {
		t.Fatalf("network project got chats: %+v, %v", chats, err)
	}
}

func TestDiscussOutsideProjectFolderUsesSessionChat(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &seatRunner{} })
	home, other := t.TempDir(), t.TempDir()
	first := discussIn(t, h, map[string]any{"folder": home, "session_id": "s1"})
	if first.Scope != ChatScopeFolderlessTemporary || first.ExpiresAt.IsZero() {
		t.Fatalf("folderless chat: %+v", first)
	}
	if again := discussIn(t, h, map[string]any{"folder": other, "session_id": "s1"}); again.Chat != first.Chat {
		t.Fatalf("session's chat not reused from another folder: %+v", again)
	}
	if second := discussIn(t, h, map[string]any{"folder": home, "session_id": "s2"}); second.Chat == first.Chat {
		t.Fatal("two sessions share a temporary chat")
	}
	// A topic of an agent is its own; shared names the one of every session.
	own := discussIn(t, h, map[string]any{"folder": home, "topic": "scratch", "session_id": "s1"})
	if again := discussIn(t, h, map[string]any{"folder": other, "topic": "Scratch", "session_id": "s1"}); own.Scope != ChatScopeFolderlessTemporary ||
		again.Chat != own.Chat || own.Chat == first.Chat {
		t.Fatalf("own folderless topic: %+v again %+v", own, again)
	}
	if theirs := discussIn(t, h, map[string]any{"folder": home, "topic": "scratch", "session_id": "s3"}); theirs.Chat == own.Chat {
		t.Fatal("two sessions share an own topic")
	}
	named := discussIn(t, h, map[string]any{"folder": home, "topic": "scratch", "session_id": "s1", "shared": true})
	if again := discussIn(t, h, map[string]any{"folder": other, "topic": "scratch", "session_id": "s3", "shared": true}); named.Scope != ChatScopeFolderless ||
		time.Until(named.ExpiresAt) < TempChatIdle || again.Chat != named.Chat || named.Chat == own.Chat {
		t.Fatalf("named folderless chat: %+v again %+v", named, again)
	}
	for _, b := range h.app.s.Bindings {
		if b.Dir != "" || b.Chat == nil || b.Chat.Project != "" {
			t.Fatalf("a folderless session bound a folder or project: %+v", b)
		}
	}
	// Its hooks read the replies to its own messages in its chats.
	q := url.Values{"folder": {home}, "session": {"s1"}}
	if code, raw := h.do(t, http.MethodGet, "/unread?"+q.Encode(), "", nil); code != http.StatusOK {
		t.Fatalf("folderless session unread: %d %s", code, raw)
	}
}

// chatViewOf is the local chat view of binding pid in the project list.
func chatViewOf(t *testing.T, h *harness, pid string) LocalChatView {
	t.Helper()
	for _, p := range h.app.Projects() {
		if p.ID == pid {
			if p.Chat == nil {
				t.Fatalf("project %s has no local chat view", pid)
			}
			return *p.Chat
		}
	}
	t.Fatalf("project %s not listed", pid)
	return LocalChatView{}
}

// A seat keeps its chat waiting only for work that runs by itself: messages
// whose turns failed (needs_human) or that wait past the hop limit (paused)
// wait for a person.
func TestSeatWaitsSkipsFailedAndPaused(t *testing.T) {
	pend := []node.SeatPending{{ID: "m1", Ask: true}}
	for _, tc := range []struct {
		v    node.SeatView
		want bool
	}{
		{node.SeatView{Status: node.SeatOffline}, false},
		{node.SeatView{Pending: pend, Status: node.SeatOffline}, true},
		{node.SeatView{Pending: pend, Status: node.SeatBusy}, true},
		{node.SeatView{Status: node.SeatRunning}, true},
		{node.SeatView{Status: node.SeatActive, TurnQueued: true}, true},
		{node.SeatView{Pending: pend, Status: node.SeatNeedsHuman}, false},
		{node.SeatView{Pending: pend, Status: node.SeatPaused}, false},
	} {
		if got := seatWaits(tc.v); got != tc.want {
			t.Errorf("seatWaits(status %s, pending %d, queued %v) = %v, want %v",
				tc.v.Status, len(tc.v.Pending), tc.v.TurnQueued, got, tc.want)
		}
	}
}

// A temporary chat is live only while a caller waits for a reply or a turn
// runs: its owner's open session does not make it live, nor does an unread
// reply (it is for a person, not the sidebar). Not live, it says since when.
// Its owner is the stored one (settings.LocalChat.Owner).
func TestLocalChatLiveFollowsOwnerWaitersAndTurns(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &seatRunner{} })
	dir := repoDir(t)
	chat := discussIn(t, h, map[string]any{"folder": dir, "temporary": true, "session_id": "owner-1"})
	n := h.app.projects[chat.Project].n
	eventuallyApp(t, "seat's first turn", func() bool {
		seats := n.Seats()
		return len(seats) == 1 && seats[0].Status != node.SeatRunning && len(seats[0].Pending) == 0
	})
	v := chatViewOf(t, h, chat.Project)
	if v.Live || v.Waiting || v.Owner == nil || v.Owner.Session != "owner-1" || v.Owner.Provider != node.ProviderClaude || v.LastActive.IsZero() {
		t.Fatalf("idle chat of an ended owner: %+v owner %+v", v, v.Owner)
	}

	owner := node.SessionRequest{SessionID: "owner-1", Provider: node.ProviderClaude, Folder: dir}
	if code, raw := h.do(t, http.MethodPost, "/sessions", jsonOf(t, owner), nil); code != http.StatusOK {
		t.Fatalf("register session: %d %s", code, raw)
	}
	if v := chatViewOf(t, h, chat.Project); v.Live || v.LiveEndedAt.IsZero() || v.Owner == nil || v.Owner.Session != "owner-1" {
		t.Fatalf("idle chat of a live owner: %+v owner %+v", v, v.Owner)
	}
	if code, raw := h.do(t, http.MethodDelete, "/sessions/owner-1", "", nil); code != http.StatusNoContent {
		t.Fatalf("end session: %d %s", code, raw)
	}
	if v := chatViewOf(t, h, chat.Project); v.Live {
		t.Fatalf("owner ended, still live: %+v", v)
	}

	h.app.checkLive(time.Now())
	h.app.discussWaiting(chat.Project, 1)
	if v := chatViewOf(t, h, chat.Project); !v.Live || !v.Waiting || !v.LiveEndedAt.IsZero() {
		t.Fatalf("caller waits: %+v", v)
	}
	h.app.discussWaiting(chat.Project, -1)
	liveMarked := func(live bool) bool {
		h.app.mu.Lock()
		defer h.app.mu.Unlock()
		m, ok := h.app.chatLive[chat.Project]
		return ok && m.live == live && m.endedAt.IsZero() == live
	}
	eventuallyApp(t, "the wait's end noted", func() bool { return liveMarked(false) })
	// A flip seen by checkLive is dated (and published).
	h.app.mu.Lock()
	h.app.chatLive[chat.Project] = liveMark{live: true}
	ended := time.Now().Add(time.Minute)
	flipped := h.app.noteLiveLocked(ended)
	v = *h.app.localChatViewLocked(h.app.s.Bindings[h.app.bindingIndex(chat.Project)])
	h.app.mu.Unlock()
	if !flipped || v.Live || v.Waiting || !v.LiveEndedAt.Equal(ended.UTC()) {
		t.Fatalf("wait ended: flipped %v, %+v", flipped, v)
	}

	if _, err := n.SendRequest(node.SendRequest{ChatID: chat.Chat, ReplyTo: chat.ID, Body: "answer",
		Seat: chat.Seat, AuthorKind: node.AuthorAgent}); err != nil {
		t.Fatal(err)
	}
	if v := chatViewOf(t, h, chat.Project); v.Live {
		t.Fatalf("unread reply of an ended owner keeps the chat live: %+v", v)
	}
	// It expires counted from its last message, as the GC counts.
	if v := chatViewOf(t, h, chat.Project); !v.ExpiresAt.Equal(v.LastActive.Add(TempChatIdle)) {
		t.Fatalf("expires %v, last active %v", v.ExpiresAt, v.LastActive)
	}
}

// A folder's project chat and a shared topic are live only while they are in
// use (a caller waits, a turn runs), not merely because they are kept: an idle
// one leaves the local chats list (owner feedback: dead chats stayed shown).
func TestSharedLocalChatsLiveOnlyWhileInUse(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &seatRunner{} })
	dir := repoDir(t)
	project := discussIn(t, h, map[string]any{"folder": dir})
	topic := discussIn(t, h, map[string]any{"folder": dir, "topic": "Design"})
	for _, pid := range []string{project.Project, topic.Project} {
		n := h.app.projects[pid].n
		eventuallyApp(t, "seat's first turn", func() bool {
			seats := n.Seats()
			return len(seats) == 1 && seats[0].Status != node.SeatRunning && len(seats[0].Pending) == 0
		})
	}
	activity := func() LocalActivityView {
		t.Helper()
		for _, p := range h.app.Projects() {
			if p.ID == project.Project {
				if p.Chat != nil || p.Activity == nil {
					t.Fatalf("project chat view: chat %+v activity %+v", p.Chat, p.Activity)
				}
				return *p.Activity
			}
		}
		t.Fatalf("project %s not listed", project.Project)
		return LocalActivityView{}
	}
	if a := activity(); a.Live || a.Waiting || a.LastActive.IsZero() {
		t.Fatalf("idle project chat: %+v", a)
	}
	if v := chatViewOf(t, h, topic.Project); v.Live || v.Waiting {
		t.Fatalf("idle shared topic: %+v", v)
	}
	h.app.discussWaiting(project.Project, 1)
	if a := activity(); !a.Live || !a.Waiting {
		t.Fatalf("caller waits in the project chat: %+v", a)
	}
	h.app.discussWaiting(project.Project, -1)
	if a := activity(); a.Live {
		t.Fatalf("wait ended, project chat still live: %+v", a)
	}
	for _, p := range h.app.Projects() {
		if p.Scope == settings.ProjectScopeNetwork && p.Activity != nil {
			t.Fatalf("network project with local activity: %+v", p)
		}
	}
}

func TestGCRemovesOnlyEndedIdleTemporaryChats(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &seatRunner{} })
	dir := repoDir(t)
	live := node.SessionRequest{SessionID: "live-1", Provider: node.ProviderClaude, Folder: dir}
	project := discussIn(t, h, map[string]any{"folder": dir})
	if code, raw := h.do(t, http.MethodPost, "/sessions", jsonOf(t, live), nil); code != http.StatusOK {
		t.Fatalf("register session: %d %s", code, raw)
	}
	ended := discussIn(t, h, map[string]any{"folder": t.TempDir(), "session_id": "gone-1"})
	living := discussIn(t, h, map[string]any{"folder": dir, "temporary": true, "session_id": live.SessionID})
	pending := discussIn(t, h, map[string]any{"folder": t.TempDir(), "session_id": "gone-2"})
	named := discussIn(t, h, map[string]any{"folder": t.TempDir(), "topic": "keep"})
	for _, r := range []localChatResult{ended, living, named} {
		n := h.app.projects[r.Project].n
		for _, s := range n.Seats() {
			if err := n.RemoveSeat(s.ID); err != nil { // nothing pending for a seat
				t.Fatal(err)
			}
		}
	}
	// The pending chat has a reply its asker has not read.
	pendingNode := h.app.projects[pending.Project].n
	eventuallyApp(t, "seat's first turn", func() bool {
		seats := pendingNode.Seats()
		return len(seats) == 1 && seats[0].Status != node.SeatRunning && len(seats[0].Pending) == 0
	})
	if _, err := pendingNode.SendRequest(node.SendRequest{ChatID: pending.Chat, ReplyTo: pending.ID, Body: "answer",
		Seat: pending.Seat, AuthorKind: node.AuthorAgent}); err != nil {
		t.Fatal(err)
	}
	h.app.gcLocalChats(time.Now())
	if len(h.app.s.Bindings) != 5 {
		t.Fatalf("removed a chat before it was idle: %d bindings", len(h.app.s.Bindings))
	}
	gcAfterJump(h)
	if !hasBinding(h, ended.Project) {
		t.Fatal("temporary chat expired on a clock jump")
	}
	gcAt(h, h.ticked.Add(TempChatIdle+time.Hour))
	h.app.mu.Lock()
	defer h.app.mu.Unlock()
	for what, keep := range map[string]string{"project": project.Project, "live session's": living.Project,
		"pending": pending.Project, "named": named.Project} {
		if h.app.bindingIndex(keep) < 0 {
			t.Fatalf("removed the %s chat", what)
		}
	}
	if h.app.bindingIndex(ended.Project) >= 0 || h.app.projects[ended.Project] != nil {
		t.Fatal("ended idle temporary chat kept")
	}
}

// threadRunner runs seat turns at once and gives each new session its own
// thread id; resumes are the threads its turns resumed.
type threadRunner struct {
	mu      sync.Mutex
	n       int
	resumes []string
}

func (*threadRunner) Launch(context.Context, node.LaunchSpec) error { return nil }
func (*threadRunner) Direct(string) bool                            { return true }
func (r *threadRunner) Run(_ context.Context, spec node.LaunchSpec, started func(string)) error {
	r.mu.Lock()
	id := spec.ResumeID
	if id == "" {
		r.n++
		id = fmt.Sprintf("%s-thread-%d", spec.Provider, r.n)
	} else {
		r.resumes = append(r.resumes, id)
	}
	r.mu.Unlock()
	started(id)
	return nil
}

func (r *threadRunner) resumed(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Contains(r.resumes, id)
}

// waitFor polls fn for up to 10 s (a seat turn waits for the node's 2 s poll).
func waitLong(t *testing.T, what string, fn func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if fn() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// seatThread is the thread of the only seat of local chat project pid once
// its turn ended.
func seatThread(t *testing.T, h *harness, pid string) string {
	t.Helper()
	var id string
	waitLong(t, "seat thread of "+pid, func() bool {
		h.app.mu.Lock()
		c := h.app.projects[pid]
		h.app.mu.Unlock()
		if c == nil {
			return false
		}
		seats := c.n.Seats()
		if len(seats) != 1 || seats[0].SessionID == "" || seats[0].Status == node.SeatRunning || len(seats[0].Pending) > 0 {
			return false
		}
		id = seats[0].SessionID
		return true
	})
	return id
}

// Q1: an agent session in a project folder asks in its own chat, one per
// (project, session, topic), and its thread with the asked agent continues
// there; a person and shared keep the folder's project chat.
func TestDiscussAgentSessionsOwnTheirChats(t *testing.T) {
	runner := &threadRunner{}
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = runner })
	dir := repoDir(t)
	human := discussIn(t, h, map[string]any{"folder": dir})
	first := discussIn(t, h, map[string]any{"folder": dir, "session_id": "s1"})
	if human.Scope != ChatScopeProject || first.Scope != ChatScopeProjectTemporary || first.Project == human.Project {
		t.Fatalf("own chat: %+v project chat: %+v", first, human)
	}
	thread := seatThread(t, h, first.Project)
	again := discussIn(t, h, map[string]any{"folder": dir, "session_id": "s1"})
	if again.Project != first.Project || again.Chat != first.Chat || again.Seat != first.Seat {
		t.Fatalf("second ask left the session's chat: %+v first %+v", again, first)
	}
	waitLong(t, "second ask resumes the thread", func() bool { return runner.resumed(thread) })
	other := discussIn(t, h, map[string]any{"folder": dir, "session_id": "s2"})
	if other.Project == first.Project || other.Project == human.Project || seatThread(t, h, other.Project) == thread {
		t.Fatalf("two sessions share a chat or thread: %+v %+v", other, first)
	}
	api := discussIn(t, h, map[string]any{"folder": dir, "session_id": "s1", "topic": "api"})
	db := discussIn(t, h, map[string]any{"folder": dir, "session_id": "s1", "topic": "db"})
	if api.Project == db.Project || api.Project == first.Project || api.Topic != "api" {
		t.Fatalf("topics of one session: %+v %+v", api, db)
	}
	if again := discussIn(t, h, map[string]any{"folder": dir, "session_id": "s1", "topic": "API"}); again.Project != api.Project {
		t.Fatalf("topic not continued: %+v", again)
	}
	if shared := discussIn(t, h, map[string]any{"folder": dir, "session_id": "s1", "shared": true}); shared.Project != human.Project {
		t.Fatalf("shared left the project chat: %+v", shared)
	}
	h.app.mu.Lock()
	i := h.app.bindingIndex(first.Project)
	lc := h.app.s.Bindings[i].Chat
	if o := lc.Owner; o == nil || o.Session != "s1" || o.Provider != node.ProviderClaude || o.Agent != "" || !lc.Temporary {
		h.app.mu.Unlock()
		t.Fatalf("owner of the session's chat: %+v", lc)
	}
	// A temporary chat of an older build (no owner) is its creator's once
	// the settings are loaded (migrateChatOwners).
	s := h.app.s
	s.Bindings = slices.Clone(s.Bindings)
	legacy := *lc
	legacy.Owner = nil
	s.Bindings[i].Chat = &legacy
	s, migrated := migrateChatOwners(s)
	if o := s.Bindings[i].Chat.Owner; !migrated || o == nil || o.Session != "s1" || h.app.s.Bindings[i].Chat.Owner == nil {
		h.app.mu.Unlock()
		t.Fatalf("migrated owner %+v", o)
	}
	h.app.s = s
	h.app.mu.Unlock()
	if again := discussIn(t, h, map[string]any{"folder": dir, "session_id": "s1"}); again.Project != first.Project {
		t.Fatalf("legacy chat of the session not reused: %+v", again)
	}
	code, raw := h.do(t, http.MethodPost, "/discuss", jsonOf(t, map[string]any{"folder": dir, "provider": node.ProviderCodex,
		"body": "x", "session_id": "s1", "source": node.ProviderClaude, "shared": true, "temporary": true}), nil)
	if code != http.StatusBadRequest {
		t.Fatalf("shared temporary: %d %s", code, raw)
	}
}

// Each subagent of a session owns its chat and thread, reused on its next
// ask; an ask with no agent id is the session's own.
func TestDiscussSubagentsOwnTheirThreads(t *testing.T) {
	runner := &threadRunner{}
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = runner })
	dir := repoDir(t)
	ask := func(agent string) localChatResult {
		req := map[string]any{"folder": dir, "session_id": "s1"}
		if agent != "" {
			req["agent_id"], req["agent_type"] = agent, "Explore"
		}
		return discussIn(t, h, req)
	}
	main, a, b := ask(""), ask("agent-a"), ask("agent-b")
	if main.Project == a.Project || a.Project == b.Project || main.Project == b.Project {
		t.Fatalf("subagents share a chat: main %+v a %+v b %+v", main, a, b)
	}
	threads := map[string]string{}
	for name, r := range map[string]localChatResult{"main": main, "a": a, "b": b} {
		threads[name] = seatThread(t, h, r.Project)
	}
	if threads["a"] == threads["b"] || threads["a"] == threads["main"] {
		t.Fatalf("subagents share a thread: %v", threads)
	}
	for name, r := range map[string]localChatResult{"a": ask("agent-a"), "b": ask("agent-b"), "main": ask("")} {
		want := map[string]localChatResult{"main": main, "a": a, "b": b}[name]
		if r.Project != want.Project || r.Seat != want.Seat {
			t.Fatalf("%s's second ask left its chat: %+v, first %+v", name, r, want)
		}
		waitLong(t, name+"'s thread resumed", func() bool { return runner.resumed(threads[name]) })
	}
	h.app.mu.Lock()
	o := h.app.s.Bindings[h.app.bindingIndex(a.Project)].Chat.Owner
	h.app.mu.Unlock()
	if o == nil || o.Session != "s1" || o.Agent != "agent-a" || o.AgentType != "Explore" {
		t.Fatalf("subagent owner: %+v", o)
	}
	code, raw := h.do(t, http.MethodPost, "/discuss", jsonOf(t, map[string]any{"folder": dir, "provider": node.ProviderCodex,
		"body": "x", "session_id": "s1", "source": node.ProviderClaude, "agent_id": "bad id"}), nil)
	if code != http.StatusBadRequest {
		t.Fatalf("invalid agent id: %d %s", code, raw)
	}
}

// removeSeats removes every seat of local chat pid: nothing is pending for one.
func removeSeats(t *testing.T, h *harness, pid string) *node.Node {
	t.Helper()
	n := h.app.projects[pid].n
	for _, s := range n.Seats() {
		if err := n.RemoveSeat(s.ID); err != nil {
			t.Fatal(err)
		}
	}
	return n
}

// An owned chat with no seat and no message goes EmptyChatGrace after its
// last use although its owner lives; one with a message stays, and so does
// an empty one a discuss caller waits in.
func TestOwnedEmptyChatCollectedWhileOwnerLive(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &threadRunner{} })
	dir := repoDir(t)
	discussIn(t, h, map[string]any{"folder": dir})
	registerSession(t, h, "s1", dir, "agent-a")
	used := discussIn(t, h, map[string]any{"folder": dir, "session_id": "s1"})
	seatThread(t, h, used.Project)
	removeSeats(t, h, used.Project)
	var empty, waited string
	h.app.mu.Lock()
	for _, agent := range []string{"agent-a", "agent-b"} {
		pid, err := h.app.addLocalLocked(t.Context(), "", &settings.LocalChat{Temporary: true, Folder: dir, LastUsed: time.Now().UTC(),
			Owner: &settings.LocalChatOwner{Session: "s1", Agent: agent}}, "empty")
		if err != nil {
			h.app.mu.Unlock()
			t.Fatal(err)
		}
		empty, waited = waited, pid
	}
	h.app.mu.Unlock()
	h.app.discussWaiting(waited, 1)
	defer h.app.discussWaiting(waited, -1)
	h.app.gcLocalChats(time.Now())
	if !hasBinding(h, empty) {
		t.Fatal("empty chat removed within its grace")
	}
	gcAfterJump(h)
	if !hasBinding(h, empty) {
		t.Fatal("empty chat expired on a clock jump")
	}
	gcAt(h, h.ticked.Add(EmptyChatGrace+time.Second))
	if hasBinding(h, empty) || !hasBinding(h, used.Project) || !hasBinding(h, waited) {
		t.Fatalf("empty %v used %v waited in %v", hasBinding(h, empty), hasBinding(h, used.Project), hasBinding(h, waited))
	}
}

// A discuss that fails after it made a new chat leaves neither the chat nor
// a seat behind.
func TestFailedDiscussLeavesNothing(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &threadRunner{} })
	dir := repoDir(t)
	discussIn(t, h, map[string]any{"folder": dir})
	h.app.mu.Lock()
	before := len(h.app.s.Bindings)
	h.app.mu.Unlock()
	for _, mode := range []string{"temporary", "until_done"} {
		code, raw := h.do(t, http.MethodPost, "/discuss", jsonOf(t, map[string]any{"folder": dir, "provider": node.ProviderCodex,
			"body": "x", mode: true, "seat": "seat-00000000"}), nil)
		if code == http.StatusOK {
			t.Fatalf("%s discuss from an unknown seat: %d %s", mode, code, raw)
		}
		h.app.mu.Lock()
		after := len(h.app.s.Bindings)
		h.app.mu.Unlock()
		if after != before {
			t.Fatalf("failed %s discuss left a binding: %d -> %d (%d %s)", mode, before, after, code, raw)
		}
	}
}

// Asking again in one's own chat writes no settings: its activity is its
// messages. Only a new session using it is recorded.
func TestDiscussAgainWritesNoSettings(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &threadRunner{} })
	dir := repoDir(t)
	first := discussIn(t, h, map[string]any{"folder": dir, "temporary": true, "session_id": "s1"})
	before, err := os.ReadFile(h.app.path)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		discussIn(t, h, map[string]any{"folder": dir, "chat": first.Chat, "session_id": "s1"})
	}
	if after, _ := os.ReadFile(h.app.path); string(after) != string(before) {
		t.Fatal("a repeated discuss rewrote the settings")
	}
	discussIn(t, h, map[string]any{"folder": dir, "chat": first.Chat, "session_id": "s2"})
	h.app.mu.Lock()
	sessions := h.app.s.Bindings[h.app.bindingIndex(first.Project)].Chat.Sessions
	h.app.mu.Unlock()
	if !slices.Equal(sessions, []string{"s1", "s2"}) {
		t.Fatalf("sessions %v", sessions)
	}
}

// A local project made for a discuss from a subfolder binds the whole work
// tree, so the root and its other subfolders share it.
func TestAutoLocalProjectBindsGitRoot(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &threadRunner{} })
	root := repoDir(t)
	sub, other := filepath.Join(root, "a", "b"), filepath.Join(root, "c")
	for _, d := range []string{sub, other} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	first := discussIn(t, h, map[string]any{"folder": sub})
	for _, d := range []string{root, other} {
		if again := discussIn(t, h, map[string]any{"folder": d}); again.Project != first.Project {
			t.Fatalf("%s got its own project: %+v first %+v", d, again, first)
		}
	}
	if dir := h.app.Settings().Bindings[0].Dir; dir != root {
		t.Fatalf("bound %q, want the work tree %q", dir, root)
	}
}

// At the project cap the least recently used idle local project leaves to make
// room: seatless first, then seated idle, then one with only idle child chats
// (cascading its children first). Projects with a live registered session or a
// protected child chat (UntilDone) stay.
func TestRetireIdleLocalProjectPicksLeastRecentlyUsed(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &threadRunner{} })
	project := func(dir string) localChatResult {
		r := discussIn(t, h, map[string]any{"folder": dir})
		seatThread(t, h, r.Project) // its turn ended: its last activity is now
		time.Sleep(10 * time.Millisecond)
		return r
	}
	old, newer, seated := project(repoDir(t)), project(repoDir(t)), project(repoDir(t))
	chatDir, liveDir, protectedDir := repoDir(t), repoDir(t), repoDir(t)
	withChat := project(chatDir)
	childTopic := discussIn(t, h, map[string]any{"folder": chatDir, "topic": "t"})
	seatThread(t, h, childTopic.Project)
	withLiveSession := project(liveDir)
	registerSession(t, h, "live-local-sess", liveDir)
	withUntilDone := project(protectedDir)
	udChild := discussIn(t, h, map[string]any{"folder": protectedDir, "until_done": true})
	seatThread(t, h, udChild.Project)
	for _, r := range []localChatResult{old, newer, withChat, withLiveSession, withUntilDone} {
		removeSeats(t, h, r.Project)
	}
	retire := func() bool {
		h.app.mu.Lock()
		defer h.app.mu.Unlock()
		return h.app.retireIdleLocalProjectLocked(time.Now())
	}
	if !retire() || hasBinding(h, old.Project) || !hasBinding(h, newer.Project) {
		t.Fatalf("first: old %v newer %v", hasBinding(h, old.Project), hasBinding(h, newer.Project))
	}
	if !retire() || hasBinding(h, newer.Project) {
		t.Fatal("second: newer kept")
	}
	if !retire() || hasBinding(h, seated.Project) || !hasBinding(h, withChat.Project) {
		t.Fatalf("third: seated %v withChat %v", hasBinding(h, seated.Project), hasBinding(h, withChat.Project))
	}
	if !retire() || hasBinding(h, withChat.Project) || hasBinding(h, childTopic.Project) {
		t.Fatalf("fourth: withChat %v childTopic %v", hasBinding(h, withChat.Project), hasBinding(h, childTopic.Project))
	}
	if retire() || !hasBinding(h, withLiveSession.Project) || !hasBinding(h, withUntilDone.Project) || !hasBinding(h, udChild.Project) {
		t.Fatalf("fifth retired protected project: liveSession=%v withUntilDone=%v udChild=%v",
			hasBinding(h, withLiveSession.Project), hasBinding(h, withUntilDone.Project), hasBinding(h, udChild.Project))
	}
}

// A local project and chat whose folder was removed (an agent's git worktree)
// are shown as folder_missing and collected once nothing waits in them; a
// chat with an unread reply stays, and so does its project.
func TestGCCollectsLocalBindingsOfRemovedFolders(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &seatRunner{} })
	gone, held, kept := repoDir(t), repoDir(t), repoDir(t)
	project := discussIn(t, h, map[string]any{"folder": gone})
	topic := discussIn(t, h, map[string]any{"folder": gone, "topic": "t"})
	waiting := discussIn(t, h, map[string]any{"folder": held, "session_id": "gone-1"})
	h.app.mu.Lock()
	heldProject := h.app.localProjectOfLocked(held)
	h.app.mu.Unlock()
	other := discussIn(t, h, map[string]any{"folder": kept})
	for _, r := range []localChatResult{project, topic, other} {
		n := h.app.projects[r.Project].n
		for _, s := range n.Seats() {
			if err := n.RemoveSeat(s.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	heldNode := h.app.projects[waiting.Project].n
	eventuallyApp(t, "seat's first turn", func() bool {
		seats := heldNode.Seats()
		return len(seats) == 1 && seats[0].Status != node.SeatRunning && len(seats[0].Pending) == 0
	})
	if _, err := heldNode.SendRequest(node.SendRequest{ChatID: waiting.Chat, ReplyTo: waiting.ID, Body: "answer",
		Seat: waiting.Seat, AuthorKind: node.AuthorAgent}); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{gone, held} {
		if err := os.RemoveAll(d); err != nil {
			t.Fatal(err)
		}
	}
	problems := map[string]string{}
	for _, p := range h.app.Projects() {
		problems[p.ID] = p.Problem
	}
	for id, want := range map[string]string{project.Project: "folder_missing", topic.Project: "folder_missing",
		waiting.Project: "folder_missing", heldProject: "folder_missing", other.Project: ""} {
		if problems[id] != want {
			t.Fatalf("project %s problem %q, want %q", id, problems[id], want)
		}
	}
	h.app.gcLocalChats(time.Now())
	h.app.mu.Lock()
	defer h.app.mu.Unlock()
	for _, id := range []string{project.Project, topic.Project} {
		if h.app.bindingIndex(id) >= 0 || h.app.projects[id] != nil {
			t.Fatalf("binding %s of a removed folder kept", id)
		}
	}
	// The unread reply keeps its chat, and the chat its project.
	for _, id := range []string{waiting.Project, heldProject, other.Project} {
		if h.app.bindingIndex(id) < 0 {
			t.Fatalf("binding %s removed", id)
		}
	}
}

// A folder on a volume that is not there (an unplugged drive) is not gone.
func TestFolderGone(t *testing.T) {
	dir := t.TempDir()
	if folderGone(dir) || folderGone("") {
		t.Fatal("an existing folder or none is gone")
	}
	if !folderGone(filepath.Join(dir, "removed")) {
		t.Fatal("a removed folder is not gone")
	}
	if runtime.GOOS == "windows" {
		for _, v := range "ZYXWVUTSRQPONMLKJIHG" {
			root := string(v) + `:\`
			if _, err := os.Stat(root); err != nil {
				if folderGone(root + "project") {
					t.Fatalf("a folder of the absent volume %s is gone", root)
				}
				break
			}
		}
	}
}

// gitWorktree makes a git repository and a linked worktree of it outside its
// folder (as an agent's worktree); it skips the test without git.
func gitWorktree(t *testing.T) (main, worktree string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	main, worktree = filepath.Join(root, "main"), filepath.Join(root, "wt")
	if err := os.Mkdir(main, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"commit", "-q", "--allow-empty", "-m", "init"}, {"worktree", "add", "-q", worktree}} {
		cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", main, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...) // #nosec G204 -- fixed git commands in a test folder
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return main, worktree
}

// sameFolder reports whether a and b are one folder, however spelled.
func sameFolder(a, b string) bool {
	sa, err := os.Stat(a)
	if err != nil {
		return false
	}
	sb, err := os.Stat(b)
	return err == nil && os.SameFile(sa, sb)
}

// A discuss from a linked worktree joins the main checkout's project instead
// of making one for the worktree; an agent's chat there works in the
// worktree and leaves with it.
func TestLinkedWorktreeJoinsMainProject(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &seatRunner{} })
	main, wt := gitWorktree(t)
	first := discussIn(t, h, map[string]any{"folder": wt})
	bs := h.app.Settings().Bindings
	if len(bs) != 1 || bs[0].Chat != nil || !sameFolder(bs[0].Dir, main) {
		t.Fatalf("a worktree's first discuss bound %+v, want the main checkout %s", bs, main)
	}
	if again := discussIn(t, h, map[string]any{"folder": main}); again.Project != first.Project {
		t.Fatalf("the main checkout got another project: %+v, first %+v", again, first)
	}
	own := discussIn(t, h, map[string]any{"folder": wt, "session_id": "wt-session"})
	h.app.mu.Lock()
	lc := h.app.s.Bindings[h.app.bindingIndex(own.Project)].Chat
	h.app.mu.Unlock()
	if lc == nil || lc.Project != first.Project || !sameFolder(lc.Folder, wt) {
		t.Fatalf("the worktree agent's chat %+v, want of project %s in %s", lc, first.Project, wt)
	}
	n := h.app.projects[own.Project].n
	for _, s := range n.Seats() {
		if err := n.RemoveSeat(s.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}
	h.app.gcLocalChats(time.Now())
	h.app.mu.Lock()
	defer h.app.mu.Unlock()
	if h.app.bindingIndex(own.Project) >= 0 || h.app.bindingIndex(first.Project) < 0 {
		t.Fatalf("after the worktree went: %+v", h.app.s.Bindings)
	}
}

// Unread replies keep retired, expired temporary, and folder_missing local
// bindings only up to StaleUnreadTTL; collecting a folder_missing child chat
// also unblocks GC of its parent folder_missing project. Live, UntilDone and
// named chats go then too, unused for LocalIdleTTL; the project of a live
// session stays.
func TestGCExpiresStaleUnreadAndUnblocksMissingFolderProject(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &threadRunner{} })
	dir, goneDir := repoDir(t), repoDir(t)
	project := discussIn(t, h, map[string]any{"folder": dir})
	registerSession(t, h, "live-owner", dir)
	registerSession(t, h, "retire-owner", dir)

	replyUnread := func(r localChatResult) {
		t.Helper()
		seatThread(t, h, r.Project)
		n := h.app.projects[r.Project].n
		if _, err := n.SendRequest(node.SendRequest{ChatID: r.Chat, ReplyTo: r.ID, Body: "answer", Seat: r.Seat, AuthorKind: node.AuthorAgent}); err != nil {
			t.Fatal(err)
		}
		if !localChatState(h.app.projects[r.Project], nil).unread {
			t.Fatalf("reply in %s is not unread", r.Project)
		}
	}

	retired := discussIn(t, h, map[string]any{"folder": dir, "session_id": "retire-owner"})
	replyUnread(retired)
	endSession(t, h, "retire-owner")
	now := time.Now()
	h.app.retireOwnedChats(now)
	h.app.retireOwnedChats(now.Add(RetireGrace))

	expired := discussIn(t, h, map[string]any{"folder": dir, "session_id": "unwatched-owner"})
	replyUnread(expired)

	goneChat := discussIn(t, h, map[string]any{"folder": goneDir, "session_id": "gone-owner"})
	replyUnread(goneChat)
	h.app.mu.Lock()
	goneProject := h.app.localProjectOfLocked(goneDir)
	h.app.mu.Unlock()
	if err := os.RemoveAll(goneDir); err != nil {
		t.Fatal(err)
	}

	liveChat := discussIn(t, h, map[string]any{"folder": dir, "session_id": "live-owner"})
	replyUnread(liveChat)
	untilDone := discussIn(t, h, map[string]any{"folder": dir, "until_done": true, "session_id": "ud-owner"})
	replyUnread(untilDone)
	named := discussIn(t, h, map[string]any{"folder": dir, "topic": "keep", "session_id": "topic-owner", "shared": true})
	replyUnread(named)

	// Before StaleUnreadTTL, all unread replies remain protected.
	five := time.Now().Add(5 * day)
	gcAt(h, five)
	gcAfterJump(h)
	jumped := h.ticked
	gcAt(h, jumped.Add(StaleUnreadTTL-time.Hour))
	for name, pid := range map[string]string{
		"retired": retired.Project, "expired": expired.Project, "goneChat": goneChat.Project, "goneProject": goneProject,
		"liveChat": liveChat.Project, "untilDone": untilDone.Project, "named": named.Project,
	} {
		if !hasBinding(h, pid) {
			t.Fatalf("%s removed before StaleUnreadTTL", name)
		}
	}

	// Past StaleUnreadTTL, dead unread bindings (and the unblocked folder_missing project) are collected.
	gcAt(h, jumped.Add(StaleUnreadTTL+time.Hour))
	for name, pid := range map[string]string{
		"retired": retired.Project, "expired": expired.Project, "goneChat": goneChat.Project, "goneProject": goneProject,
		"liveChat": liveChat.Project, "untilDone": untilDone.Project, "named": named.Project,
	} {
		if hasBinding(h, pid) {
			t.Fatalf("%s kept past StaleUnreadTTL", name)
		}
	}
	if !hasBinding(h, project.Project) {
		t.Fatal("the project of a live session removed")
	}
}

// retireIdleLocalChatLocked evicts dead chats first (clean before unread), then
// LRU idle temporary chats, then idle shared topics, while protecting UntilDone,
// live-session, waiting, and healthy unread chats.
func TestRetireIdleLocalChatPriorityAndProtection(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &threadRunner{} })
	dir := repoDir(t)
	discussIn(t, h, map[string]any{"folder": dir})
	registerSession(t, h, "live-1", dir)

	mk := func(req map[string]any) localChatResult {
		t.Helper()
		r := discussIn(t, h, req)
		seatThread(t, h, r.Project)
		time.Sleep(10 * time.Millisecond)
		return r
	}
	replyUnread := func(r localChatResult) {
		t.Helper()
		n := h.app.projects[r.Project].n
		if _, err := n.SendRequest(node.SendRequest{ChatID: r.Chat, ReplyTo: r.ID, Body: "answer", Seat: r.Seat, AuthorKind: node.AuthorAgent}); err != nil {
			t.Fatal(err)
		}
		if !localChatState(h.app.projects[r.Project], nil).unread {
			t.Fatalf("reply in %s is not unread", r.Project)
		}
	}
	markRetired := func(pid string) {
		t.Helper()
		h.app.mu.Lock()
		defer h.app.mu.Unlock()
		i := h.app.bindingIndex(pid)
		lc := *h.app.s.Bindings[i].Chat
		lc.Retired = time.Now().UTC()
		if err := h.app.saveLocalChatLocked(i, lc); err != nil {
			t.Fatal(err)
		}
	}

	deadClean := mk(map[string]any{"folder": dir, "temporary": true})
	markRetired(deadClean.Project)
	deadUnread := mk(map[string]any{"folder": dir, "session_id": "dead-unread"})
	replyUnread(deadUnread)
	markRetired(deadUnread.Project)
	idleTemp := mk(map[string]any{"folder": dir, "temporary": true})
	idleTopic := mk(map[string]any{"folder": dir, "topic": "design"})

	untilDone := mk(map[string]any{"folder": dir, "until_done": true})
	liveOwned := mk(map[string]any{"folder": dir, "session_id": "live-1"})
	freshUnread := mk(map[string]any{"folder": dir, "session_id": "fresh-unread"})
	replyUnread(freshUnread)
	waiting := mk(map[string]any{"folder": dir, "temporary": true})
	h.app.discussWaiting(waiting.Project, 1)
	defer h.app.discussWaiting(waiting.Project, -1)

	evict := func() bool {
		h.app.mu.Lock()
		defer h.app.mu.Unlock()
		return h.app.retireIdleLocalChatLocked(time.Now())
	}

	for _, want := range []struct {
		name string
		pid  string
	}{
		{"deadClean", deadClean.Project},
		{"deadUnread", deadUnread.Project},
		{"idleTemp", idleTemp.Project},
		{"idleTopic", idleTopic.Project},
	} {
		if !evict() || hasBinding(h, want.pid) {
			t.Fatalf("expected %s (%s) to be evicted", want.name, want.pid)
		}
	}
	if evict() {
		t.Fatal("evicted a protected chat")
	}
	for name, pid := range map[string]string{
		"untilDone": untilDone.Project, "liveOwned": liveOwned.Project,
		"freshUnread": freshUnread.Project, "waiting": waiting.Project,
	} {
		if !hasBinding(h, pid) {
			t.Fatalf("protected chat %s was evicted", name)
		}
	}
}

// At MaxLocalChats, discuss evicts a dead/idle local chat to make room; when
// every slot is protected (UntilDone), discuss returns too_many_projects.
func TestDiscussEvictsAtMaxLocalChats(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &threadRunner{} })
	dir := repoDir(t)
	discussIn(t, h, map[string]any{"folder": dir})

	// Add 1 retired unread chat and fill the remaining MaxLocalChats-1 slots with UntilDone chats.
	retired := discussIn(t, h, map[string]any{"folder": dir, "session_id": "retired-unread"})
	seatThread(t, h, retired.Project)
	if _, err := h.app.projects[retired.Project].n.SendRequest(node.SendRequest{
		ChatID: retired.Chat, ReplyTo: retired.ID, Body: "answer", Seat: retired.Seat, AuthorKind: node.AuthorAgent,
	}); err != nil {
		t.Fatal(err)
	}
	if !localChatState(h.app.projects[retired.Project], nil).unread {
		t.Fatal("retired chat reply is not unread")
	}
	h.app.mu.Lock()
	ri := h.app.bindingIndex(retired.Project)
	rlc := *h.app.s.Bindings[ri].Chat
	rlc.Retired = time.Now().UTC()
	if err := h.app.saveLocalChatLocked(ri, rlc); err != nil {
		h.app.mu.Unlock()
		t.Fatal(err)
	}
	for range settings.MaxLocalChats - 1 {
		b := newBinding(t, "")
		b.Scope = settings.ProjectScopeLocal
		b.Chat = &settings.LocalChat{Temporary: true, UntilDone: true, Folder: dir, LastUsed: time.Now().UTC()}
		h.app.s.Bindings = append(h.app.s.Bindings, b)
	}
	h.app.mu.Unlock()

	// Creating a new UntilDone chat succeeds by evicting the retired chat.
	added := discussIn(t, h, map[string]any{"folder": dir, "until_done": true})
	if hasBinding(h, retired.Project) || !hasBinding(h, added.Project) {
		t.Fatalf("retired=%v added=%v", hasBinding(h, retired.Project), hasBinding(h, added.Project))
	}

	// Now all MaxLocalChats slots are UntilDone: another discuss returns 409 too_many_projects.
	code, raw := h.do(t, http.MethodPost, "/discuss", jsonOf(t, map[string]any{
		"folder": dir, "provider": node.ProviderCodex, "body": "question", "temporary": true,
	}), nil)
	if code != http.StatusConflict {
		t.Fatalf("at full protected cap: %d %s, want 409", code, raw)
	}
}

// Creating or joining a network project at MaxProjects retires an idle local
// project to make room.
func TestCreateAndJoinProjectRetiresIdleLocalProjectAtCap(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &threadRunner{} })
	idle1 := discussIn(t, h, map[string]any{"folder": repoDir(t)})
	seatThread(t, h, idle1.Project)
	removeSeats(t, h, idle1.Project)
	idle2 := discussIn(t, h, map[string]any{"folder": repoDir(t)})
	seatThread(t, h, idle2.Project)
	removeSeats(t, h, idle2.Project)

	h.app.mu.Lock()
	for len(h.app.s.Bindings) < settings.MaxProjects {
		h.app.s.Bindings = append(h.app.s.Bindings, newBinding(t, ""))
	}
	h.app.mu.Unlock()

	var created ProjectView
	if code, raw := h.api(t, http.MethodPost, "projects", map[string]any{"name": "Net1"}, &created); code != http.StatusOK {
		t.Fatalf("create project at cap with idle local project: %d %s", code, raw)
	}
	if hasBinding(h, idle1.Project) || !hasBinding(h, created.ID) {
		t.Fatalf("idle1=%v created=%v", hasBinding(h, idle1.Project), hasBinding(h, created.ID))
	}

	net2 := newBinding(t, "")
	invite := config.FormatInvite(net2.ID, net2.Epoch, net2.Secret)
	var joined JoinResult
	if code, raw := h.api(t, http.MethodPost, "projects/join", map[string]any{"invite": invite}, &joined); code != http.StatusOK {
		t.Fatalf("join project at cap with idle local project: %d %s", code, raw)
	}
	if hasBinding(h, idle2.Project) || !hasBinding(h, net2.ID) {
		t.Fatalf("idle2=%v joined=%v", hasBinding(h, idle2.Project), hasBinding(h, net2.ID))
	}
}

// Regression (#45): at MaxProjects, idle local projects that kept their seat or
// idle child topic chats still auto-evict instead of deadlocking discuss with
// too_many_projects.
func TestDiscussEvictsSeatedAndTopicLocalProjectsAtMaxProjects(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &threadRunner{} })
	seated := discussIn(t, h, map[string]any{"folder": repoDir(t)})
	seatThread(t, h, seated.Project)

	topicDir := repoDir(t)
	topicChild := discussIn(t, h, map[string]any{"folder": topicDir, "topic": "audit"})
	seatThread(t, h, topicChild.Project)
	h.app.mu.Lock()
	topicProj := h.app.localProjectOfLocked(topicDir)
	for settings.ProjectCount(h.app.s.Bindings) < settings.MaxProjects {
		h.app.s.Bindings = append(h.app.s.Bindings, newBinding(t, ""))
	}
	h.app.mu.Unlock()

	// First discuss in a new repo evicts the seated idle local project.
	next1 := discussIn(t, h, map[string]any{"folder": repoDir(t)})
	seatThread(t, h, next1.Project)
	if hasBinding(h, seated.Project) || !hasBinding(h, next1.Project) {
		t.Fatalf("seated=%v next1=%v", hasBinding(h, seated.Project), hasBinding(h, next1.Project))
	}
	// Make next1 busy so the next discuss must cascade-evict topicProj + topicChild.
	h.app.discussWaiting(next1.Project, 1)
	defer h.app.discussWaiting(next1.Project, -1)

	next2 := discussIn(t, h, map[string]any{"folder": repoDir(t)})
	if hasBinding(h, topicProj) || hasBinding(h, topicChild.Project) || !hasBinding(h, next2.Project) {
		t.Fatalf("topicProj=%v topicChild=%v next2=%v", hasBinding(h, topicProj), hasBinding(h, topicChild.Project), hasBinding(h, next2.Project))
	}
}

// When both MaxProjects and MaxLocalChats are full and every local chat is
// protected, discuss in a new folder that needs a local chat returns 409
// without evicting an idle local project.
func TestDiscussDoesNotEvictProjectWhenChatCapProtected(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &threadRunner{} })
	idle := discussIn(t, h, map[string]any{"folder": repoDir(t)})
	seatThread(t, h, idle.Project)
	dir := repoDir(t)

	h.app.mu.Lock()
	for settings.ProjectCount(h.app.s.Bindings) < settings.MaxProjects {
		h.app.s.Bindings = append(h.app.s.Bindings, newBinding(t, ""))
	}
	for range settings.MaxLocalChats {
		b := newBinding(t, "")
		b.Scope = settings.ProjectScopeLocal
		b.Chat = &settings.LocalChat{Temporary: true, UntilDone: true, Folder: dir, LastUsed: time.Now().UTC()}
		h.app.s.Bindings = append(h.app.s.Bindings, b)
	}
	h.app.mu.Unlock()

	code, raw := h.do(t, http.MethodPost, "/discuss", jsonOf(t, map[string]any{
		"folder": dir, "provider": node.ProviderCodex, "body": "question", "topic": "new-topic",
	}), nil)
	if code != http.StatusConflict {
		t.Fatalf("at full protected chat cap: %d %s, want 409", code, raw)
	}
	if !hasBinding(h, idle.Project) {
		t.Fatal("idle local project was evicted even though chat cap could not be freed")
	}
}

// When both MaxProjects and MaxLocalChats are full, a project whose only child
// is the lone evictable chat cascade-evicts both and frees slots for the new
// project and its chat.
func TestDiscussEvictsProjectWithChildWhenBothCapsFull(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &threadRunner{} })
	oldDir := repoDir(t)
	oldChild := discussIn(t, h, map[string]any{"folder": oldDir, "topic": "old-topic"})
	seatThread(t, h, oldChild.Project)

	h.app.mu.Lock()
	oldProj := h.app.localProjectOfLocked(oldDir)
	for settings.ProjectCount(h.app.s.Bindings) < settings.MaxProjects {
		h.app.s.Bindings = append(h.app.s.Bindings, newBinding(t, ""))
	}
	for len(h.app.s.Bindings)-settings.ProjectCount(h.app.s.Bindings) < settings.MaxLocalChats {
		b := newBinding(t, "")
		b.Scope = settings.ProjectScopeLocal
		b.Chat = &settings.LocalChat{Temporary: true, UntilDone: true, Folder: oldDir, LastUsed: time.Now().UTC()}
		h.app.s.Bindings = append(h.app.s.Bindings, b)
	}
	h.app.mu.Unlock()

	added := discussIn(t, h, map[string]any{"folder": repoDir(t), "topic": "fresh-topic"})
	if hasBinding(h, oldProj) || hasBinding(h, oldChild.Project) || !hasBinding(h, added.Project) {
		t.Fatalf("oldProj=%v oldChild=%v added=%v", hasBinding(h, oldProj), hasBinding(h, oldChild.Project), hasBinding(h, added.Project))
	}
}

// FinishRequested UntilDone chats stay protected while unread replies are fresh
// (README contract), evict immediately once drained and read, and evict past
// StaleUnreadTTL.
func TestRetireIdleLocalChatFinishRequested(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &threadRunner{} })
	dir := repoDir(t)
	discussIn(t, h, map[string]any{"folder": dir})

	finished := discussIn(t, h, map[string]any{"folder": dir, "until_done": true, "session_id": "ud-1"})
	seatThread(t, h, finished.Project)
	n := h.app.projects[finished.Project].n
	reply, err := n.SendRequest(node.SendRequest{
		ChatID: finished.Chat, ReplyTo: finished.ID, Body: "answer", Seat: finished.Seat, AuthorKind: node.AuthorAgent,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !localChatState(h.app.projects[finished.Project], nil).unread {
		t.Fatal("reply in finished chat is not unread")
	}
	if code, raw := h.do(t, http.MethodPost, "/discuss/finish", jsonOf(t, map[string]string{"chat": finished.Chat}), nil); code != http.StatusOK {
		t.Fatalf("finish: %d %s", code, raw)
	}

	evictAt := func(at time.Time) bool {
		h.app.mu.Lock()
		defer h.app.mu.Unlock()
		return h.app.retireIdleLocalChatLocked(at)
	}
	// Fresh unread reply keeps the finished chat protected.
	if evictAt(time.Now()) || !hasBinding(h, finished.Project) {
		t.Fatal("FinishRequested chat with fresh unread reply was evicted")
	}
	// Once read, it evicts immediately at cap without waiting for the GC ticker.
	if _, err := n.Ack(finished.Chat, node.AckRequest{IDs: []string{reply.ID}}); err != nil {
		t.Fatal(err)
	}
	if !evictAt(time.Now()) || hasBinding(h, finished.Project) {
		t.Fatal("drained and read FinishRequested chat was not evicted")
	}

	// Past StaleUnreadTTL, an unread FinishRequested chat evicts too.
	stale := discussIn(t, h, map[string]any{"folder": dir, "until_done": true, "session_id": "ud-2"})
	seatThread(t, h, stale.Project)
	if _, err := h.app.projects[stale.Project].n.SendRequest(node.SendRequest{
		ChatID: stale.Chat, ReplyTo: stale.ID, Body: "old answer", Seat: stale.Seat, AuthorKind: node.AuthorAgent,
	}); err != nil {
		t.Fatal(err)
	}
	if !localChatState(h.app.projects[stale.Project], nil).unread {
		t.Fatal("reply in stale chat is not unread")
	}
	if code, raw := h.do(t, http.MethodPost, "/discuss/finish", jsonOf(t, map[string]string{"chat": stale.Chat}), nil); code != http.StatusOK {
		t.Fatalf("finish stale: %d %s", code, raw)
	}
	jumped := time.Now().Add(StaleUnreadTTL + time.Hour)
	h.app.threads.Tick(jumped)
	if evictAt(jumped) {
		t.Fatal("evicted unread chat on a clock jump")
	}
	due := jumped.Add(StaleUnreadTTL)
	ticks(h.app, jumped, due)
	h.app.threads.Tick(due)
	if !evictAt(due) || hasBinding(h, stale.Project) {
		t.Fatal("FinishRequested chat past StaleUnreadTTL was not evicted")
	}
}

// gcLocalChats removes child chats before their parent project and keeps the
// parent while any child stays, never stranding an orphan chat.
func TestGCRemovesChildrenBeforeParentProject(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &threadRunner{} })
	goneDir := repoDir(t)
	child := discussIn(t, h, map[string]any{"folder": goneDir, "topic": "t"})
	seatThread(t, h, child.Project)
	removeSeats(t, h, child.Project)
	protected := discussIn(t, h, map[string]any{"folder": goneDir, "until_done": true})
	seatThread(t, h, protected.Project)
	removeSeats(t, h, protected.Project)
	h.app.mu.Lock()
	parent := h.app.localProjectOfLocked(goneDir)
	h.app.mu.Unlock()
	if err := os.RemoveAll(goneDir); err != nil {
		t.Fatal(err)
	}
	// First GC removes the idle child but keeps parent because protected stays.
	h.app.gcLocalChats(time.Now())
	if hasBinding(h, child.Project) || !hasBinding(h, protected.Project) || !hasBinding(h, parent) {
		t.Fatalf("with protected child: child=%v protected=%v parent=%v",
			hasBinding(h, child.Project), hasBinding(h, protected.Project), hasBinding(h, parent))
	}
	// Once protected finishes, GC removes protected first and then parent.
	if code, raw := h.do(t, http.MethodPost, "/discuss/finish", jsonOf(t, map[string]string{"chat": protected.Chat}), nil); code != http.StatusOK {
		t.Fatalf("finish: %d %s", code, raw)
	}
	h.app.gcLocalChats(time.Now())
	if hasBinding(h, protected.Project) || hasBinding(h, parent) {
		t.Fatalf("after finish GC: protected=%v parent=%v", hasBinding(h, protected.Project), hasBinding(h, parent))
	}
}

// A local project with a live registered session stays protected from both
// cap eviction and GC even after its folder disappears from disk.
func TestGoneLocalProjectWithLiveSessionProtected(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &threadRunner{} })
	goneDir := repoDir(t)
	proj := discussIn(t, h, map[string]any{"folder": goneDir})
	seatThread(t, h, proj.Project)
	child := discussIn(t, h, map[string]any{"folder": goneDir, "topic": "t"})
	seatThread(t, h, child.Project)
	registerSession(t, h, "gone-live-sess", goneDir)

	if err := os.RemoveAll(goneDir); err != nil {
		t.Fatal(err)
	}
	h.app.mu.Lock()
	evicted := h.app.retireIdleLocalProjectLocked(time.Now())
	h.app.mu.Unlock()
	if evicted || !hasBinding(h, proj.Project) || !hasBinding(h, child.Project) {
		t.Fatalf("gone project with live session was evicted: evicted=%v proj=%v child=%v",
			evicted, hasBinding(h, proj.Project), hasBinding(h, child.Project))
	}
	h.app.gcLocalChats(time.Now())
	if !hasBinding(h, proj.Project) {
		t.Fatal("gone project with live session was collected by GC")
	}

	// Once the session ends, both cap eviction and GC can reclaim the gone project.
	endSession(t, h, "gone-live-sess")
	h.app.mu.Lock()
	evicted = h.app.retireIdleLocalProjectLocked(time.Now())
	h.app.mu.Unlock()
	if !evicted || hasBinding(h, proj.Project) || hasBinding(h, child.Project) {
		t.Fatalf("after session end: evicted=%v proj=%v child=%v",
			evicted, hasBinding(h, proj.Project), hasBinding(h, child.Project))
	}
}

// An in-flight POST /discuss holds its chosen binding via discussWaiters until
// SendRequest finishes, so a concurrent eviction at MaxProjects cannot drop it.
func TestDiscussProtectsBindingDuringSend(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &threadRunner{} })
	dir := repoDir(t)
	first := discussIn(t, h, map[string]any{"folder": dir})
	seatThread(t, h, first.Project)

	// Hold the per-project discuss lock to pause a second POST /discuss right
	// between discussContextLocked and SendRequest.
	dmu := h.app.discussLock(first.Project)
	dmu.Lock()
	done := make(chan int, 1)
	go func() {
		code, _ := h.do(t, http.MethodPost, "/discuss", jsonOf(t, map[string]string{
			"folder": dir, "provider": node.ProviderCodex, "body": "concurrent",
		}), nil)
		done <- code
	}()
	eventuallyApp(t, "discuss holds waiter on binding", func() bool {
		h.app.mu.Lock()
		defer h.app.mu.Unlock()
		return h.app.discussWaiters[first.Project] > 0
	})
	h.app.mu.Lock()
	evicted := h.app.retireIdleLocalProjectLocked(time.Now())
	h.app.mu.Unlock()
	dmu.Unlock()
	if evicted || !hasBinding(h, first.Project) {
		t.Fatalf("in-flight discuss binding was evicted: evicted=%v has=%v", evicted, hasBinding(h, first.Project))
	}
	if code := <-done; code != http.StatusOK {
		t.Fatalf("in-flight discuss failed: %d", code)
	}
}
