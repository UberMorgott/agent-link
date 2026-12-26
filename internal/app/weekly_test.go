package app

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

// gcAt collects at at, with a look at the clock every day until then.
func gcAt(h *harness, at time.Time) {
	if h.ticked.IsZero() {
		h.ticked = time.Now().Add(-2 * day)
		h.app.threads.Tick(h.ticked)
	}
	for h.ticked.Before(at) {
		h.ticked = h.ticked.Add(min(day, at.Sub(h.ticked)))
		h.app.threads.Tick(h.ticked)
	}
	h.app.gcLocalChats(at)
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
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher, a.Version = &threadRunner{}, "0.6.50" })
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
	gcAt(h, first.Add(LocalIdleTTL-time.Hour))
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
	gcAt(h, due)
	if hasBinding(h, done.Project) || !hasBinding(h, topic.Project) || !hasBinding(h, project.Project) {
		t.Fatalf("until_done kept %v, topic kept %v, project of a chat kept %v", hasBinding(h, done.Project), hasBinding(h, topic.Project), hasBinding(h, project.Project))
	}
	gcAt(h, first.Add(LocalIdleTTL+time.Hour))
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
	if alone, err := node.StoredLocal(left[0]); alone || err == nil {
		t.Fatalf("the scope is no data of a node: %v, %v", alone, err)
	}
	if err := os.Remove(filepath.Join(left[0], leftScopeFile)); err != nil {
		t.Fatal(err)
	}
	if alone, err := node.StoredLocal(left[0]); !alone || err != nil {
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
		gcAt(h, time.Now().Add(LocalIdleTTL+time.Hour))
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
	if unused(settings.ProjectBinding{Chat: &settings.LocalChat{}}, c, st, h.app.weekIdle(h.ticked)) {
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
	gcAt(h, joined.Add(LocalIdleTTL+time.Minute))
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
	gcAt(h, made.Add(LocalIdleTTL-time.Second))
	if !hasBinding(h, empty) {
		t.Fatal("an empty project went before its time")
	}
	c := h.app.projects[closed]
	st := localChatState(c, nil)
	st.used = made.Add(-day)
	if unused(settings.ProjectBinding{}, c, st, h.app.weekIdle(h.ticked)) {
		t.Fatal("a project whose chat was closed later is unused")
	}
	gcAt(h, time.Now().Add(LocalIdleTTL+time.Minute))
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

// A clock that jumped ahead, or that nobody looked at lately, removes no unused
// chat: its days count from the jump.
func TestUnusedChatsClockJump(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &threadRunner{} })
	chat := discussIn(t, h, map[string]any{"folder": t.TempDir(), "topic": "plan"})
	seatThread(t, h, chat.Project)
	h.app.threads.Tick(time.Now())
	jumped := time.Now().Add(8 * day)
	h.app.gcLocalChats(jumped)
	if !hasBinding(h, chat.Project) {
		t.Fatal("removed before a look at the clock")
	}
	h.ticked = jumped
	h.app.threads.Tick(jumped)
	h.app.gcLocalChats(jumped)
	gcAt(h, jumped.Add(LocalIdleTTL-time.Hour))
	if !hasBinding(h, chat.Project) {
		t.Fatal("removed by a clock that jumped")
	}
	gcAt(h, jumped.Add(LocalIdleTTL))
	if hasBinding(h, chat.Project) {
		t.Fatal("kept a week after the jump")
	}
}

// What was used after the GC looked at it stays.
func TestUnusedChatUsedMeanwhile(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &threadRunner{} })
	chat := discussIn(t, h, map[string]any{"folder": t.TempDir(), "topic": "plan"})
	seatThread(t, h, chat.Project)
	due := usedAt(t, h, chat.Project).Add(LocalIdleTTL)
	gcAt(h, due.Add(-time.Second))
	h.app.threads.Tick(due)
	cs := h.app.gcCandidates(due)
	if _, ok := cs[chat.Project]; !ok {
		t.Fatal("an unused chat is no candidate")
	}
	time.Sleep(20 * time.Millisecond)
	if _, err := h.app.projects[chat.Project].n.SendRequest(node.SendRequest{ChatID: chat.Chat, Body: "note", AuthorKind: node.AuthorHuman}); err != nil {
		t.Fatal(err)
	}
	h.app.gcLeave(due, cs)
	if !hasBinding(h, chat.Project) {
		t.Fatal("removed although it was used meanwhile")
	}
}

// Joining again is use, although it changes nothing else.
func TestRejoinCountsAsUse(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &seatRunner{} })
	dir := repoDir(t)
	discussIn(t, h, map[string]any{"folder": dir})
	hookSession(t, h, map[string]any{"session_id": "s-1", "provider": "claude", "folder": dir})
	join := map[string]any{"session_id": "s-1", "source": "claude", "topic": "plan"}
	in := joinAs(t, h, join)
	time.Sleep(20 * time.Millisecond)
	again := time.Now()
	if out := joinAs(t, h, join); out.Seat != in.Seat {
		t.Fatalf("joined again as %+v, was %+v", out, in)
	}
	if at := usedAt(t, h, in.Project); at.Before(again.Add(-time.Millisecond)) {
		t.Fatalf("joined again at %v, used %v", again, at)
	}
}

// gcWriter collects, long after, while a send answers: the send is not over yet.
type gcWriter struct {
	*httptest.ResponseRecorder
	gc func()
}

func (w gcWriter) Write(b []byte) (int, error) {
	w.gc()
	return w.ResponseRecorder.Write(b)
}

// A chat stays until a send that was routed to it is over; one that left before
// takes none.
func TestSendHoldsItsChat(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &threadRunner{} })
	chat := discussIn(t, h, map[string]any{"folder": t.TempDir(), "topic": "plan"})
	seatThread(t, h, chat.Project)
	n := h.app.projects[chat.Project].n
	at := time.Now().Add(LocalIdleTTL + time.Hour)
	body := jsonOf(t, map[string]any{"chat_id": chat.Chat, "body": "note"})
	for name, send := range map[string]func(w http.ResponseWriter){
		"control API": func(w http.ResponseWriter) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/send", strings.NewReader(body))
			r.Host = "127.0.0.1"
			h.app.controlAPI().ServeHTTP(w, r)
		},
		"page": func(w http.ResponseWriter) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(body))
			r.SetPathValue("pid", chat.Project)
			h.app.projectSend(w, r)
		},
	} {
		w := gcWriter{httptest.NewRecorder(), func() { gcAt(h, at) }}
		send(w)
		if w.Code != http.StatusOK || !hasBinding(h, chat.Project) {
			t.Fatalf("%s: %d %s, chat kept %v", name, w.Code, w.Body, hasBinding(h, chat.Project))
		}
	}
	gcAt(h, at)
	if hasBinding(h, chat.Project) {
		t.Fatal("held after the sends")
	}
	if _, ok := h.app.pinContext(chat.Project, n); ok {
		t.Fatal("a chat that left was held")
	}
}
