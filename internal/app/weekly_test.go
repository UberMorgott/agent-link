package app

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/UberMorgott/agent-link/internal/node"
	"github.com/UberMorgott/agent-link/internal/settings"
)

// editBinding changes the binding of pid in the running app.
func editBinding(t *testing.T, h *harness, pid string, f func(*settings.ProjectBinding)) {
	t.Helper()
	h.app.mu.Lock()
	defer h.app.mu.Unlock()
	s := h.app.s
	s.Bindings = append([]settings.ProjectBinding(nil), s.Bindings...)
	f(&s.Bindings[h.app.bindingIndex(pid)])
	h.app.s = s
}

// usedAt is when local binding pid was last used.
func usedAt(t *testing.T, h *harness, pid string) time.Time {
	t.Helper()
	h.app.mu.Lock()
	defer h.app.mu.Unlock()
	return localChatState(h.app.projects[pid], h.app.s.Bindings[h.app.bindingIndex(pid)].Chat).used
}

// Every kind of local chat goes LocalIdleTTL after its last use, not before, with
// an unread reply too; its folder's project goes with the last of them.
func TestUnusedLocalChatsLeave(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &threadRunner{} })
	dir := repoDir(t)
	project := discussIn(t, h, map[string]any{"folder": dir})
	topic := discussIn(t, h, map[string]any{"folder": dir, "topic": "plan"})
	done := discussIn(t, h, map[string]any{"folder": dir, "until_done": true})
	for _, r := range []localChatResult{project, topic, done} {
		seatThread(t, h, r.Project)
	}
	if _, err := h.app.projects[topic.Project].n.SendRequest(node.SendRequest{ChatID: topic.Chat, ReplyTo: topic.ID, Body: "answer",
		Seat: topic.Seat, AuthorKind: node.AuthorAgent}); err != nil {
		t.Fatal(err)
	}
	v := chatViewOf(t, h, topic.Project)
	if want := usedAt(t, h, topic.Project).Add(LocalIdleTTL); !v.ExpiresAt.Equal(want) {
		t.Fatalf("expires %v, want %v", v.ExpiresAt, want)
	}
	first := usedAt(t, h, project.Project)
	h.app.gcLocalChats(first.Add(LocalIdleTTL - time.Hour))
	for _, r := range []localChatResult{project, topic, done} {
		if !hasBinding(h, r.Project) {
			t.Fatalf("%+v removed after 6d23h", r)
		}
	}
	// The project alone is due: its chats hold it.
	editBinding(t, h, topic.Project, func(b *settings.ProjectBinding) {
		lc := *b.Chat
		lc.LastUsed = first.Add(time.Hour)
		b.Chat = &lc
	})
	due := usedAt(t, h, done.Project).Add(LocalIdleTTL)
	h.app.gcLocalChats(due)
	if hasBinding(h, done.Project) || !hasBinding(h, topic.Project) || !hasBinding(h, project.Project) {
		t.Fatalf("until_done kept %v, topic kept %v, project of a chat kept %v", hasBinding(h, done.Project), hasBinding(h, topic.Project), hasBinding(h, project.Project))
	}
	h.app.gcLocalChats(first.Add(LocalIdleTTL + time.Hour))
	if hasBinding(h, topic.Project) || hasBinding(h, project.Project) {
		t.Fatal("the unused topic or its project stayed")
	}
	left, err := filepath.Glob(filepath.Join(h.app.leftRoot(), topic.Project+"-*"))
	if err != nil || len(left) != 1 {
		t.Fatalf("left data: %v, %v", left, err)
	}
	if scope, err := os.ReadFile(filepath.Join(left[0], leftScopeFile)); err != nil || string(scope) != settings.ProjectScopeLocal {
		t.Fatalf("scope of the left data: %q, %v", scope, err)
	}
	// A build that noted no scope left the same data.
	if alone, err := node.StoredAlone(left[0]); alone || err == nil {
		t.Fatalf("the scope is no data of a node: %v, %v", alone, err)
	}
	if err := os.Remove(filepath.Join(left[0], leftScopeFile)); err != nil {
		t.Fatal(err)
	}
	if alone, err := node.StoredAlone(left[0]); !alone || err != nil {
		t.Fatalf("data of a local chat: alone %v, %v", alone, err)
	}
}

// A chat stays while a turn of it runs, a discuss caller waits, its seats go, it
// does not run or its age is unknown; messages for a stopped seat do not hold it.
func TestUnusedLocalChatHeld(t *testing.T) {
	run := &drainRunner{started: make(chan struct{}), release: make(chan struct{})}
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = run })
	chat := discussIn(t, h, map[string]any{"folder": t.TempDir(), "topic": "plan"})
	<-run.started
	gc := func() bool {
		h.app.gcLocalChats(time.Now().Add(LocalIdleTTL + time.Hour))
		return hasBinding(h, chat.Project)
	}
	if !gc() {
		t.Fatal("removed while a turn runs")
	}
	close(run.release)
	seatThread(t, h, chat.Project)
	h.app.discussWaiting(chat.Project, 1)
	if !gc() {
		t.Fatal("removed while a caller waits")
	}
	h.app.discussWaiting(chat.Project, -1)
	set := func(f func(a *App)) {
		h.app.mu.Lock()
		defer h.app.mu.Unlock()
		f(h.app)
	}
	set(func(a *App) { a.retiring = map[string]bool{chat.Project: true} })
	if !gc() {
		t.Fatal("removed while its seats go")
	}
	c := h.app.projects[chat.Project]
	set(func(a *App) { a.retiring = nil; delete(a.projects, chat.Project) })
	if !gc() {
		t.Fatal("removed while it does not run")
	}
	set(func(a *App) { a.projects[chat.Project] = c })
	st := localChatState(c, nil)
	st.used = time.Time{}
	if unused(settings.ProjectBinding{Chat: &settings.LocalChat{}}, c, st, time.Now()) {
		t.Fatal("a chat of unknown age is unused")
	}
	if _, err := c.n.StopSeat(chat.Seat); err != nil {
		t.Fatal(err)
	}
	askSeat(t, c.n, chat.Seat, "later")
	if gc() {
		t.Fatal("a message for a stopped seat holds the chat")
	}
}

// Work a seat does by itself holds its chat; what waits for a person does not.
func TestSeatRuns(t *testing.T) {
	pend := []node.SeatPending{{ID: "m1", Ask: true}}
	stoppedSeat, joined := node.Seat{Pending: pend, Stopped: true}, node.Seat{Pending: pend, Joined: true}
	for i, tc := range []struct {
		v       node.SeatView
		stopped bool
		want    bool
	}{
		{node.SeatView{Pending: pend, Status: node.SeatOffline}, false, true},
		{node.SeatView{Pending: pend, Status: node.SeatOffline}, true, false},
		{node.SeatView{Pending: pend, Status: node.SeatNeedsHuman}, false, false},
		{node.SeatView{Seat: stoppedSeat, Status: node.SeatStopped}, false, false},
		{node.SeatView{Seat: joined, Status: node.SeatIdle}, false, false},
		{node.SeatView{Status: node.SeatRunning}, true, true},
		{node.SeatView{TurnQueued: true}, true, true},
	} {
		if got := seatRuns(tc.v, tc.stopped); got != tc.want {
			t.Errorf("%d: %+v runs %v", i, tc.v, got)
		}
	}
}

// Joining counts as use; a joined session that is live does not hold an unused
// chat, which takes its seat and registration there alone.
func TestUnusedChatOfJoinedSession(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &seatRunner{} })
	dir := repoDir(t)
	project := discussIn(t, h, map[string]any{"folder": dir})
	hookSession(t, h, map[string]any{"session_id": "s-1", "provider": "claude", "folder": dir})
	topic := discussIn(t, h, map[string]any{"folder": dir, "topic": "plan"})
	removeSeats(t, h, topic.Project)
	time.Sleep(20 * time.Millisecond)
	joined := time.Now()
	in := joinAs(t, h, map[string]any{"session_id": "s-1", "source": "claude", "topic": "plan"})
	editBinding(t, h, in.Project, func(b *settings.ProjectBinding) {
		lc := *b.Chat
		lc.LastUsed = joined.Add(-time.Hour)
		b.Chat = &lc
	})
	if at := usedAt(t, h, in.Project); in.Project != topic.Project || at.Before(joined) {
		t.Fatalf("a chat just joined was used %v", at)
	}
	h.app.gcLocalChats(joined.Add(LocalIdleTTL + time.Minute))
	if hasBinding(h, in.Project) {
		t.Fatal("a joined live session holds an unused chat")
	}
	if _, ok := h.app.projects[project.Project].n.SessionLive("s-1"); !ok || !hasBinding(h, project.Project) {
		t.Fatal("the session ended, or the project it lives in went")
	}
	if again := joinAs(t, h, map[string]any{"session_id": "s-1", "source": "claude", "topic": "plan"}); again.Project == in.Project {
		t.Fatalf("joined again %+v", again)
	}
}

// A folder's local project without messages goes by its age, unless a session is
// live in it or it has settings of its own; other networks never go.
func TestUnusedLocalProjectLeaves(t *testing.T) {
	h := newHarness(t, func(a *App) { a.Launcher = &seatRunner{} })
	if code, raw := h.do(t, http.MethodPost, "/ui/api/settings", jsonOf(t, map[string]any{"node": "alice", "listen": "127.0.0.1:0", "handler": "none"}), h.tokenHdr()); code != http.StatusOK {
		t.Fatalf("save: %d %s", code, raw)
	}
	var network ProjectView
	if code, raw := h.api(t, http.MethodPost, "projects", map[string]any{"name": "Shared", "dir": repoDir(t)}, &network); code != http.StatusOK {
		t.Fatalf("network project: %d %s", code, raw)
	}
	local := func() (pid, dir string) {
		dir = repoDir(t)
		return localProjectForTest(t, h, "Local", dir).ID, dir
	}
	empty, _ := local()
	living, dir := local()
	registerSession(t, h, "s-1", dir)
	depth := 3
	kept := map[string]string{"network": network.ID, "live session": living}
	for name, set := range map[string]func(*settings.ProjectBinding){
		"autonomy":    func(b *settings.ProjectBinding) { b.Autonomy = settings.AutonomyOff },
		"depth":       func(b *settings.ProjectBinding) { b.MaxAutoDepth = &depth },
		"stop":        func(b *settings.ProjectBinding) { b.StopAgents = true },
		"alias":       func(b *settings.ProjectBinding) { b.Alias = "mine" },
		"launch mode": func(b *settings.ProjectBinding) { b.LaunchMode = node.LaunchTerminal },
	} {
		kept[name], _ = local()
		editBinding(t, h, kept[name], set)
	}
	kept["renamed"], _ = local()
	if _, err := h.app.projects[kept["renamed"]].n.Rename("Renamed"); err != nil {
		t.Fatal(err)
	}
	closed, _ := local()
	n := h.app.projects[closed].n
	chat, err := n.NewProjectChat(nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.CloseChat(chat.ID); err != nil {
		t.Fatal(err)
	}
	made := h.app.projects[empty].n.ProjectMeta().CreatedAt
	h.app.gcLocalChats(made.Add(LocalIdleTTL - time.Second))
	if !hasBinding(h, empty) {
		t.Fatal("an empty project went before its time")
	}
	c := h.app.projects[closed]
	st := localChatState(c, nil)
	st.used = made.Add(-day)
	if unused(settings.ProjectBinding{}, c, st, made.Add(LocalIdleTTL-time.Hour)) {
		t.Fatal("a project whose chat was closed later is unused")
	}
	h.app.gcLocalChats(time.Now().Add(LocalIdleTTL + time.Minute))
	if hasBinding(h, empty) {
		t.Fatal("an empty unused project stayed")
	}
	for name, pid := range kept {
		if !hasBinding(h, pid) {
			t.Errorf("%s: removed", name)
		}
	}
	if h.app.legacy == nil || h.app.Settings().Code == "" {
		t.Fatal("the legacy network went")
	}
}
