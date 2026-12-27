package app

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/UberMorgott/agent-link/internal/gitwt"
	"github.com/UberMorgott/agent-link/internal/node"
	"github.com/UberMorgott/agent-link/internal/settings"
)

// answerRunner is a seatRunner whose turns answer "<provider> says hi"; while
// hold is open they only start.
type answerRunner struct {
	seatRunner
	hold chan struct{}
}

func (r *answerRunner) Run(ctx context.Context, spec node.LaunchSpec, started func(string)) error {
	if err := r.seatRunner.Run(ctx, spec, started); err != nil {
		return err
	}
	if r.hold != nil {
		select {
		case <-r.hold:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	spec.Answer(spec.Provider + " says hi")
	return nil
}

func (r *seatRunner) prompts() (out []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.specs {
		out = append(out, s.Prompt)
	}
	return out
}

func inviteAs(t *testing.T, h *harness, req map[string]any) inviteResult {
	t.Helper()
	code, raw := h.do(t, http.MethodPost, "/invite", jsonOf(t, req), nil)
	var got inviteResult
	if err := json.Unmarshal([]byte(raw), &got); code != http.StatusOK || err != nil {
		t.Fatalf("invite %v: %d %s", req, code, raw)
	}
	return got
}

// posted is the messages with body in the chat of an invite.
func posted(t *testing.T, h *harness, in inviteResult, body string) (out []node.ChatMessage) {
	t.Helper()
	list, err := h.app.projects[in.Project].n.ChatMessages(in.Chat, 0, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range list {
		if m.Body == body {
			out = append(out, m)
		}
	}
	return out
}

func labels(in inviteResult) (out []string) {
	for _, p := range in.Participants {
		l := p.Label
		if p.New {
			l += "+"
		}
		out = append(out, l)
	}
	return out
}

func wantLabels(t *testing.T, in inviteResult, want ...string) {
	t.Helper()
	if got := labels(in); !slices.Equal(got, want) {
		t.Fatalf("participants %q, want %q", got, want)
	}
}

// One call makes the topic's chat, joins the caller, adds the agents nobody
// was and asks them in one message; their answers come to the caller's hooks.
// An open session that did not join is left alone, and a retry posts nothing.
func TestInviteStartsAgents(t *testing.T) {
	runner := &answerRunner{}
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = runner })
	dir := repoDir(t)
	other := localProjectForTest(t, h, "Site", dir)
	hookSession(t, h, map[string]any{"session_id": "s-1", "provider": "claude", "folder": dir})
	hookSession(t, h, map[string]any{"session_id": "bystander", "provider": "codex", "folder": dir})
	req := map[string]any{"session_id": "s-1", "source": "claude", "topic": "plan", "with": []string{"codex", "gemini", "codex"}, "body": "what now"}
	in := inviteAs(t, h, req)
	wantLabels(t, in, "Claude Code", "Codex+", "Gemini+")
	if in.Topic != "plan" || in.Label != "Claude Code" || in.ID == "" || in.Repeated || len(in.SeatDelivery) != 2 {
		t.Fatalf("invited %+v", in)
	}
	if m := posted(t, h, in, "what now"); len(m) != 1 || m[0].ID != in.ID || len(m[0].AskSeats) != 2 || m[0].Agent == nil || m[0].Agent.Seat != in.Seat {
		t.Fatalf("messages %+v", m)
	}
	q := url.Values{"folder": {dir}, "session": {"s-1"}}
	eventuallyApp(t, "both answers in the caller's hooks", func() bool {
		_, raw := h.do(t, http.MethodGet, "/unread?"+q.Encode(), "", nil)
		return strings.Contains(raw, "codex says hi") && strings.Contains(raw, "agy says hi")
	})
	for _, p := range runner.prompts() {
		if !strings.Contains(p, "what now") {
			t.Fatalf("a turn without the message: %s", p)
		}
	}
	again := inviteAs(t, h, req)
	if again.ID != in.ID || !again.Repeated || len(posted(t, h, in, "what now")) != 1 {
		t.Fatalf("the retry %+v", again)
	}
	q.Set("session", "bystander")
	if _, raw := h.do(t, http.MethodGet, "/unread?"+q.Encode(), "", nil); strings.Contains(raw, "what now") {
		t.Fatalf("an open session got it: %s", raw)
	}
	for _, pid := range []string{other.ID, in.Project} {
		if h.app.projects[pid].n.JoinedSeat("bystander") != "" {
			t.Fatal("an open session was joined")
		}
	}
}

// Who takes part already is asked instead of a new agent: every open session
// that joined, else the seat agent-link runs; the caller's own provider means
// another agent of it. A caller names the chat it is in by id too.
func TestInviteReusesParticipants(t *testing.T) {
	runner := &answerRunner{}
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = runner })
	dir := repoDir(t)
	joinAs(t, h, map[string]any{"session_id": "x-1", "source": "codex", "folder": dir})
	x2 := joinAs(t, h, map[string]any{"session_id": "x-2", "source": "codex", "folder": dir})
	me := map[string]any{"session_id": "s-1", "source": "claude", "folder": dir, "with": []string{"claude", "codex"}, "body": "one"}
	in := inviteAs(t, h, me)
	wantLabels(t, in, "Codex", "Codex 2", "Claude Code", "Claude+")
	if in.Chat != x2.Chat || len(posted(t, h, in, "one")[0].AskSeats) != 3 {
		t.Fatalf("invited %+v", in)
	}
	delete(me, "folder")
	me["chat"], me["body"] = in.Chat, "two"
	in = inviteAs(t, h, me)
	wantLabels(t, in, "Codex", "Codex 2", "Claude Code", "Claude")
	if ask := posted(t, h, in, "two")[0].AskSeats; len(ask) != 3 || slices.Contains(ask, in.Seat) {
		t.Fatalf("asked %q", ask)
	}
	h.wantCode(t, "/invite", map[string]any{"session_id": "s-9", "source": "claude", "chat": in.Chat, "with": []string{"codex"}, "body": "q"}, http.StatusNotFound, "not_joined")
	// A chat about to be removed takes no message that would be lost with it.
	h.app.mu.Lock()
	if h.app.retiring == nil {
		h.app.retiring = map[string]bool{}
	}
	h.app.retiring[in.Project] = true
	h.app.mu.Unlock()
	me["body"] = "three"
	h.wantCode(t, "/invite", me, http.StatusNotFound, "not_joined")
}

// A joined session that would wait for its person, its window closed or
// nothing waking it, is not counted on: an agent agent-link runs answers.
func TestInviteNeedsNoWindow(t *testing.T) {
	runner := &answerRunner{}
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = runner })
	dir := repoDir(t)
	x := joinAs(t, h, map[string]any{"session_id": "x-1", "source": "codex", "folder": dir})
	hookSession(t, h, map[string]any{"session_id": "x-1", "provider": "codex", "folder": dir, "wake": "next-event", "idle": true})
	n := h.app.projects[x.Project].n
	if s, live := n.SessionLive("x-1"); !live || !s.Idle || n.AnswersAlone("x-1") {
		t.Fatalf("session %+v live %v", s, live)
	}
	me := map[string]any{"session_id": "s-1", "source": "claude", "folder": dir, "with": []string{"codex"}, "body": "one"}
	in := inviteAs(t, h, me)
	wantLabels(t, in, "Codex", "Claude Code", "Codex 2+")
	if ask := posted(t, h, in, "one")[0].AskSeats; len(ask) != 1 || ask[0] == x.Seat {
		t.Fatalf("asked %q", ask)
	}
	if err := n.EndSession("x-1"); err != nil {
		t.Fatal(err)
	}
	me["body"] = "two"
	in = inviteAs(t, h, me)
	wantLabels(t, in, "Codex", "Claude Code", "Codex 2")
	if ask := posted(t, h, in, "two")[0].AskSeats; len(ask) != 1 || ask[0] == x.Seat {
		t.Fatalf("asked %q", ask)
	}
}

// A turn agent-link runs invites into its own chat, named by its seat or by
// its session alone.
func TestInviteFromSeat(t *testing.T) {
	runner := &answerRunner{}
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = runner })
	dir := repoDir(t)
	in := inviteAs(t, h, map[string]any{"session_id": "s-1", "source": "claude", "folder": dir, "with": []string{"codex"}, "body": "one"})
	seat := in.Participants[1].Seat
	eventuallyApp(t, "the seat's session", func() bool { return h.app.managedSeat("codex-1") == seat })
	got := inviteAs(t, h, map[string]any{"seat": seat, "session_id": "codex-1", "source": "codex", "with": []string{"claude", "gemini"}, "body": "two"})
	wantLabels(t, got, "Claude Code", "Codex", "Gemini+")
	if got.Chat != in.Chat || got.Seat != seat || posted(t, h, got, "two")[0].Agent.Seat != seat {
		t.Fatalf("invited %+v", got)
	}
	got = inviteAs(t, h, map[string]any{"session_id": "codex-1", "source": "codex", "with": []string{"codex"}, "body": "three"})
	wantLabels(t, got, "Claude Code", "Codex", "Gemini", "Codex 2+")
	h.wantCode(t, "/invite", map[string]any{"seat": seat, "topic": "x", "with": []string{"claude"}, "body": "q"}, http.StatusBadRequest, "invite_chat")
}

// A refused or failed invite leaves nothing it made: no chat, no join, no seat.
func TestInviteLeavesNothingHalfMade(t *testing.T) {
	runner := &answerRunner{}
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = runner })
	dir := repoDir(t)
	req := func(more map[string]any) map[string]any {
		out := map[string]any{"session_id": "s-1", "source": "claude", "folder": dir, "with": []string{"codex"}, "body": "q"}
		maps.Copy(out, more)
		return out
	}
	h.wantCode(t, "/invite", req(map[string]any{"with": []string{"codex", "gpt"}}), http.StatusBadRequest, "invite_with")
	h.wantCode(t, "/invite", req(map[string]any{"with": []string{}}), http.StatusBadRequest, "invite_with")
	h.wantCode(t, "/invite", req(map[string]any{"body": " "}), http.StatusBadRequest, "empty_body")
	h.wantCode(t, "/invite", req(map[string]any{"chat": "c", "topic": "t"}), http.StatusBadRequest, "invite_chat")
	h.wantCode(t, "/invite", req(map[string]any{"agent_id": "a1"}), http.StatusConflict, "join_subagent")
	h.wantCode(t, "/invite", req(map[string]any{"session_id": ""}), http.StatusBadRequest, "join_no_session")

	// The step after the join fails in a chat this call made.
	w := httptest.NewRecorder()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/invite", nil)
	ran := false
	h.app.joinShared(w, r, joinRequest{SessionID: "s-1", Source: "claude", Folder: dir, Topic: "plan"}, func(p chatPlace) bool {
		ran = p.n.JoinedSeat("s-1") == p.seat
		return false
	})
	if !ran || len(h.app.s.Bindings) != 0 {
		t.Fatalf("ran %v, left %+v", ran, h.app.s.Bindings)
	}

	// One place left: the caller takes it, the agent finds none.
	full := joinAs(t, h, map[string]any{"session_id": "x-0", "source": "codex", "folder": dir})
	n := h.app.projects[full.Project].n
	for range 6 {
		if _, err := n.AddSeat(node.SeatRequest{Provider: node.ProviderCodex, Defer: true}); err != nil {
			t.Fatal(err)
		}
	}
	h.wantCode(t, "/invite", req(map[string]any{"with": []string{"gemini"}}), http.StatusConflict, "join_full")
	if _, live := n.SessionLive("s-1"); live || n.JoinedSeat("s-1") != "" || len(n.Seats()) != 7 {
		t.Fatalf("left %+v", n.Seats())
	}
	// Room for one of two agents: neither stays; a caller that joined before does.
	joinAs(t, h, map[string]any{"session_id": "s-1", "source": "claude", "folder": dir})
	if err := n.RemoveSeat(n.Seats()[1].ID); err != nil {
		t.Fatal(err)
	}
	h.wantCode(t, "/invite", req(map[string]any{"with": []string{"gemini", "claude"}}), http.StatusConflict, "join_full")
	if n.JoinedSeat("s-1") == "" || len(n.Seats()) != 7 {
		t.Fatalf("left %+v", n.Seats())
	}
}

// The message cannot be sent (the caller's setup turn posts nothing): the seat
// added for it goes again, and the same call works once it can.
func TestInviteSendFailureRemovesSeat(t *testing.T) {
	runner := &answerRunner{hold: make(chan struct{})}
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = runner })
	site := localProjectForTest(t, h, "Site", repoDir(t))
	n := h.app.projects[site.ID].n
	codex, err := n.AddSeat(node.SeatRequest{Provider: node.ProviderCodex})
	if err != nil {
		t.Fatal(err)
	}
	eventuallyApp(t, "the setup turn", func() bool { return h.app.managedSeat("codex-1") != "" })
	req := map[string]any{"seat": codex.ID, "session_id": "codex-1", "source": "codex", "with": []string{"gemini"}, "body": "q"}
	h.wantCode(t, "/invite", req, http.StatusBadRequest, "bad_request")
	if len(n.Seats()) != 1 {
		t.Fatalf("left %+v", n.Seats())
	}
	close(runner.hold)
	eventuallyApp(t, "the turn's end", func() bool { return n.Seats()[0].Status == node.SeatOffline })
	wantLabels(t, inviteAs(t, h, req), "Codex", "Gemini+")
}

// A seat speaks only for itself: not for the open session that joined as it,
// nor for another session. One whose session is not on record yet may.
func TestInviteSeatIsTheCallers(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &answerRunner{} })
	in := joinAs(t, h, map[string]any{"session_id": "s-1", "source": "claude", "folder": repoDir(t)})
	n := h.app.projects[in.Project].n
	req := func(seat, session string) map[string]any {
		return map[string]any{"seat": seat, "session_id": session, "source": "codex", "with": []string{"gemini"}, "body": "q"}
	}
	for _, session := range []string{"", "s-1", "x-1"} {
		h.wantCode(t, "/invite", req(in.Seat, session), http.StatusNotFound, "not_joined")
	}
	fresh, err := n.AddSeat(node.SeatRequest{Provider: node.ProviderCodex, Defer: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := inviteAs(t, h, req(fresh.ID, "x-1")); got.Seat != fresh.ID {
		t.Fatalf("invited %+v", got)
	}
	if _, err := n.StartSeat(fresh.ID, false); err != nil {
		t.Fatal(err)
	}
	eventuallyApp(t, "the seat's session", func() bool { return h.app.managedSeat("codex-1") == fresh.ID })
	other := req(fresh.ID, "x-1")
	other["body"] = "another" // no retry
	h.wantCode(t, "/invite", other, http.StatusNotFound, "not_joined")
}

// fillSeats adds agents until the chat of n is full.
func fillSeats(t *testing.T, n *node.Node) {
	t.Helper()
	for len(n.Seats()) < 8 {
		if _, err := n.AddSeat(node.SeatRequest{Provider: node.ProviderCodex, Defer: true}); err != nil {
			t.Fatal(err)
		}
	}
}

// A refused invite into a full chat costs nobody a place: not the caller whose
// registration expired, nor a participant out of contact.
func TestInviteFullChatKeepsParticipants(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &answerRunner{} })
	dir := repoDir(t)
	in := joinAs(t, h, map[string]any{"session_id": "s-1", "source": "claude", "folder": dir})
	n := h.app.projects[in.Project].n
	fillSeats(t, n)
	req := map[string]any{"session_id": "s-1", "source": "claude", "chat": in.Chat, "cwd": dir, "with": []string{"gemini"}, "body": "q"}
	if err := n.EndSession("s-1"); err != nil {
		t.Fatal(err)
	}
	h.wantCode(t, "/invite", req, http.StatusConflict, "join_full")
	if _, live := n.SessionLive("s-1"); !live || n.JoinedSeat("s-1") != in.Seat {
		t.Fatalf("live %v, seats %+v", live, n.Seats())
	}

	if err := n.RemoveSeat(n.Seats()[1].ID); err != nil {
		t.Fatal(err)
	}
	gone := joinAs(t, h, map[string]any{"session_id": "gone", "source": "codex", "folder": dir})
	if err := n.EndSession("gone"); err != nil {
		t.Fatal(err)
	}
	req["with"] = []string{"gemini", "claude"} // one place could be made
	h.wantCode(t, "/invite", req, http.StatusConflict, "join_full")
	if n.JoinedSeat("gone") != gone.Seat || len(n.Seats()) != 8 {
		t.Fatalf("after two agents: %+v", n.Seats())
	}
	// The caller's own join makes it, and is taken back.
	h.wantCode(t, "/invite", map[string]any{"session_id": "s-2", "source": "claude", "folder": dir, "with": []string{"gemini"}, "body": "q"},
		http.StatusConflict, "join_full")
	if n.JoinedSeat("gone") != gone.Seat || n.JoinedSeat("s-2") != "" || len(n.Seats()) != 8 {
		t.Fatalf("after a join taken back: %+v", n.Seats())
	}
}

// A session refused by a full topic is not one of the chat's; it is once it joined.
func TestRefusedJoinLeavesNoSession(t *testing.T) {
	h := projectsHarness(t, "alice", "")
	dir := repoDir(t)
	in := joinAs(t, h, map[string]any{"session_id": "s-1", "source": "claude", "folder": dir, "topic": "plan"})
	n := h.app.projects[in.Project].n
	fillSeats(t, n)
	sessions := func() []string {
		h.app.mu.Lock()
		defer h.app.mu.Unlock()
		return h.app.s.Bindings[h.app.bindingIndex(in.Project)].Chat.Sessions
	}
	me := map[string]any{"session_id": "s-2", "source": "claude", "folder": dir, "topic": "plan"}
	h.wantCode(t, "/join", me, http.StatusConflict, "join_full")
	if got := sessions(); !slices.Equal(got, []string{"s-1"}) {
		t.Fatalf("sessions %q", got)
	}
	if err := n.RemoveSeat(n.Seats()[1].ID); err != nil {
		t.Fatal(err)
	}
	joinAs(t, h, me)
	if got := sessions(); !slices.Equal(got, []string{"s-1", "s-2"}) {
		t.Fatalf("sessions %q", got)
	}
}

// A failed call takes back the project it made only while no other chat is of it.
func TestFailedJoinKeepsProjectOfOthers(t *testing.T) {
	h := projectsHarness(t, "alice", "")
	dir := repoDir(t)
	other := ""
	w := httptest.NewRecorder()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/invite", nil)
	h.app.joinShared(w, r, joinRequest{SessionID: "s-1", Source: "claude", Folder: dir, Topic: "a"}, func(chatPlace) bool {
		h.app.mu.Lock()
		defer h.app.mu.Unlock()
		var err error
		other, _, err = h.app.discussContextLocked(t.Context(), discussRequest{Topic: "b", Shared: true, join: true}, dir, gitwt.Of(t.Context(), dir))
		if err != nil {
			t.Error(err)
		}
		return false
	})
	h.app.mu.Lock()
	defer h.app.mu.Unlock()
	i := h.app.bindingIndex(other)
	if i < 0 || len(h.app.s.Bindings) != 2 || h.app.bindingIndex(h.app.s.Bindings[i].Chat.Project) < 0 {
		t.Fatalf("left %+v", h.app.s.Bindings)
	}
}

// The same words from another project are another invite; a retry is one however
// the first call changed what is known of the session.
func TestInviteRetryIsOfOnePlace(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &answerRunner{} })
	one, two := repoDir(t), repoDir(t)
	localProjectForTest(t, h, "One", one)
	localProjectForTest(t, h, "Two", two)
	req := map[string]any{"session_id": "s-1", "source": "claude", "with": []string{"codex"}, "body": "q", "topic": "plan"}
	hookSession(t, h, map[string]any{"session_id": "s-1", "provider": "claude", "folder": one})
	first := inviteAs(t, h, req)
	hookSession(t, h, map[string]any{"session_id": "s-1", "provider": "claude", "folder": two})
	second := inviteAs(t, h, req) // still registered in the first project
	if second.Repeated || second.Project == first.Project {
		t.Fatalf("first %+v, second %+v", first, second)
	}
	if again := inviteAs(t, h, req); !again.Repeated || again.ID != second.ID {
		t.Fatalf("second %+v, again %+v", second, again)
	}

	// The project it moved to is one whose own chat it joins.
	req["session_id"] = "s-3"
	delete(req, "topic")
	hookSession(t, h, map[string]any{"session_id": "s-3", "provider": "claude", "folder": one})
	hookSession(t, h, map[string]any{"session_id": "s-3", "provider": "claude", "folder": two})
	first = inviteAs(t, h, req)
	if again := inviteAs(t, h, req); first.Project != h.app.localProjectOfLocked(two) || !again.Repeated || again.ID != first.ID {
		t.Fatalf("moved %+v, again %+v", first, again)
	}
	req["topic"] = "plan"

	sub := filepath.Join(repoDir(t), "sub") // no project yet, a session not registered
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	req["session_id"], req["cwd"] = "s-2", sub
	first = inviteAs(t, h, req)
	if again := inviteAs(t, h, req); !again.Repeated || again.ID != first.ID {
		t.Fatalf("first %+v, again %+v", first, again)
	}
}

// A session that moves to another folder while its invite waits for its thread
// is asked for where the call was made: the key and the chat are of one place.
func TestInviteStaysWhereItWasMade(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &answerRunner{} })
	one, two := repoDir(t), repoDir(t)
	first, second := localProjectForTest(t, h, "One", one), localProjectForTest(t, h, "Two", two)
	req := map[string]any{"session_id": "s-1", "source": "claude", "with": []string{"codex"}, "body": "q"}
	hookSession(t, h, map[string]any{"session_id": "s-1", "provider": "claude", "folder": one})
	free, _ := h.app.claims.try("s-1")
	free = sync.OnceFunc(free)
	defer free()
	done := make(chan string, 1)
	go func() {
		_, raw := h.do(t, http.MethodPost, "/invite", jsonOf(t, req), nil)
		done <- raw
	}()
	eventuallyApp(t, "the invite has its key", func() bool {
		h.app.mu.Lock()
		defer h.app.mu.Unlock()
		return len(h.app.invites) == 1
	})
	hookSession(t, h, map[string]any{"session_id": "s-1", "provider": "claude", "folder": two})
	free()
	var in inviteResult
	if raw := <-done; json.Unmarshal([]byte(raw), &in) != nil || in.Project != first.ID {
		t.Fatalf("invited %s, want project %s", raw, first.ID)
	}
	moved := inviteAs(t, h, req)
	if moved.Repeated || moved.Project != second.ID || len(posted(t, h, in, "q")) != 1 || len(posted(t, h, moved, "q")) != 1 {
		t.Fatalf("first %+v, moved %+v", in, moved)
	}
}

// chatSessions is the sessions on record of the local chat of binding pid.
func chatSessions(h *harness, pid string) []string {
	h.app.mu.Lock()
	defer h.app.mu.Unlock()
	return h.app.s.Bindings[h.app.bindingIndex(pid)].Chat.Sessions
}

// A join, or an invite, that cannot be saved is refused and leaves nothing; so
// does an invite whose message cannot be sent.
func TestUnsavedJoinIsRefused(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &answerRunner{} })
	dir := repoDir(t)
	in := joinAs(t, h, map[string]any{"session_id": "s-1", "source": "claude", "folder": dir, "topic": "plan"})
	n := h.app.projects[in.Project].n
	path := h.path
	setPath := func(path string) {
		h.app.mu.Lock()
		defer h.app.mu.Unlock()
		h.app.path = path
	}
	me := map[string]any{"session_id": "s-2", "source": "claude", "folder": dir, "topic": "plan", "with": []string{"codex"}, "body": "q"}
	refused := func(path string) {
		t.Helper()
		if code, raw := h.do(t, http.MethodPost, path, jsonOf(t, me), nil); code < 400 {
			t.Fatalf("%s: %d %s", path, code, raw)
		}
		if _, live := n.SessionLive("s-2"); live || len(n.Seats()) != 1 || !slices.Equal(chatSessions(h, in.Project), []string{"s-1"}) {
			t.Fatalf("%s left live %v, seats %+v, sessions %q", path, live, n.Seats(), chatSessions(h, in.Project))
		}
	}
	setPath(filepath.Join(path, "in-a-file"))
	refused("/join")
	refused("/invite")
	setPath(path)
	h.app.joinShared(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/invite", nil),
		joinRequest{SessionID: "s-2", Source: "claude", Folder: dir, Topic: "plan"}, func(p chatPlace) bool {
			if err := p.record(); err != nil {
				t.Error(err)
			}
			return false // the message could not be sent
		})
	if got := chatSessions(h, in.Project); !slices.Equal(got, []string{"s-1"}) || n.JoinedSeat("s-2") != "" {
		t.Fatalf("sessions %q", got)
	}
	joinAs(t, h, me)
	if got := chatSessions(h, in.Project); !slices.Equal(got, []string{"s-1", "s-2"}) {
		t.Fatalf("sessions %q", got)
	}
}

// A join taken back leaves the full record of the chat's sessions as it was,
// with the one it displaced, but for what others recorded meanwhile.
func TestJoinTakenBackRestoresRecord(t *testing.T) {
	h := projectsHarness(t, "alice", "")
	dir := repoDir(t)
	in := joinAs(t, h, map[string]any{"session_id": "s-1", "source": "claude", "folder": dir, "topic": "plan"})
	n := h.app.projects[in.Project].n
	touch := func(sid string) {
		t.Helper()
		h.app.mu.Lock()
		defer h.app.mu.Unlock()
		if err := h.app.touchLocalChatLocked(h.app.bindingIndex(in.Project), sid); err != nil {
			t.Fatal(err)
		}
	}
	record := func() settings.LocalChat {
		h.app.mu.Lock()
		defer h.app.mu.Unlock()
		return *h.app.s.Bindings[h.app.bindingIndex(in.Project)].Chat
	}
	for i := 2; i <= maxChatSessions; i++ {
		touch("s-" + strconv.Itoa(i))
	}
	refused := func(meanwhile func()) {
		t.Helper()
		time.Sleep(time.Millisecond) // a later LastUsed
		h.app.joinShared(httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/invite", nil),
			joinRequest{SessionID: "me", Source: "claude", Folder: dir, Topic: "plan"}, func(p chatPlace) bool {
				if err := p.record(); err != nil || !slices.Contains(record().Sessions, "me") {
					t.Errorf("record: %v, %q", err, record().Sessions)
				}
				time.Sleep(time.Millisecond)
				meanwhile()
				return false // the message could not be sent
			})
	}
	before := record()
	same := func(what string) {
		t.Helper()
		if got := record(); len(got.Sessions) != maxChatSessions || !slices.Equal(got.Sessions, before.Sessions) || !got.LastUsed.Equal(before.LastUsed) {
			t.Fatalf("%s: left %+v, was %+v", what, got, before)
		}
	}
	refused(func() {})
	same("a new participant")
	seat, err := n.JoinSeat("claude", "me") // takes part, not on record
	if err != nil {
		t.Fatal(err)
	}
	refused(func() {})
	same("a participant")
	if n.JoinedSeat("me") != seat.ID {
		t.Fatal("a participant lost its seat")
	}
	var others time.Time
	refused(func() { touch("other"); others = record().LastUsed })
	want := append(slices.Delete(slices.Clone(before.Sessions), 1, 2), "other")
	if got := record(); !slices.Equal(got.Sessions, want) || !got.LastUsed.Equal(others) {
		t.Fatalf("left %+v, want %q at %v", got, want, others)
	}
	// The displaced one comes back by itself, after another one.
	displaced := want[1]
	want = append(slices.Delete(slices.Clone(want), 1, 3), "more", displaced)
	refused(func() { touch("more"); touch(displaced) })
	if got := record(); !slices.Equal(got.Sessions, want) {
		t.Fatalf("left %q, want %q", got.Sessions, want)
	}
}

// logHook is a log that calls f with each message.
type logHook struct {
	slog.Handler
	f func(string)
}

func (logHook) Enabled(context.Context, slog.Level) bool { return true }
func (l logHook) Handle(_ context.Context, r slog.Record) error {
	l.f(r.Message)
	return nil
}
func (l logHook) WithAttrs([]slog.Attr) slog.Handler { return l }

// A discuss that posts nothing gives back the place its new agent took from a
// participant out of contact; one whose message is in the chat keeps the agent,
// though the queue could not be saved at once, and is answered as sent.
func TestDiscussFailureInFullChat(t *testing.T) {
	runner := &answerRunner{}
	var onAdded atomic.Pointer[func()]
	h := projectsHarness(t, "alice", "", func(a *App) {
		a.Launcher = runner
		a.log = slog.New(logHook{slog.DiscardHandler, func(m string) {
			if m != "seat added" {
				return
			}
			if f := onAdded.Swap(nil); f != nil {
				(*f)()
			}
		}})
	})
	dir := repoDir(t)
	localProjectForTest(t, h, "Site", dir)
	gone := joinAs(t, h, map[string]any{"session_id": "gone", "source": "codex", "folder": dir})
	n := h.app.projects[gone.Project].n
	fillSeats(t, n)
	if err := n.EndSession("gone"); err != nil {
		t.Fatal(err)
	}
	ask := func() (int, string) {
		return h.do(t, http.MethodPost, "/discuss", jsonOf(t, map[string]any{"folder": dir, "provider": "gemini", "body": "what now"}), nil)
	}
	data := h.app.projectDir(gone.Project)
	found, err := filepath.Glob(filepath.Join(data, "*", gone.Chat, "messages"))
	if err != nil || len(found) != 1 {
		t.Fatalf("messages %q, %v", found, err)
	}
	// away puts path aside, with a folder nothing replaces in its place when block.
	away := func(path string, block bool) (back func() error) {
		if err := os.Rename(path, path+".away"); err != nil {
			t.Error(err)
		}
		if block {
			if err := os.MkdirAll(filepath.Join(path, "x"), 0o700); err != nil {
				t.Error(err)
			}
		}
		return func() error { return errors.Join(os.RemoveAll(path), os.Rename(path+".away", path)) }
	}

	back := away(found[0], false)
	if code, raw := ask(); code < 400 {
		t.Fatalf("discuss: %d %s", code, raw)
	}
	if err := back(); err != nil {
		t.Fatal(err)
	}
	if n.JoinedSeat("gone") != gone.Seat || len(n.Seats()) != 8 {
		t.Fatalf("left %+v", n.Seats())
	}

	broken := func() { back = away(filepath.Join(data, "seats.json"), true) } // saved with the agent, not with its queue
	onAdded.Store(&broken)
	code, raw := ask()
	if err := back(); err != nil {
		t.Fatal(err)
	}
	var got struct {
		ID   string `json:"id"`
		Seat string `json:"seat"`
	}
	if err := json.Unmarshal([]byte(raw), &got); code != http.StatusOK || err != nil {
		t.Fatalf("discuss: %d %s", code, raw)
	}
	if m := posted(t, h, inviteResult{joinResult: gone}, "what now"); len(m) != 1 || m[0].ID != got.ID ||
		!slices.ContainsFunc(n.Seats(), func(s node.SeatView) bool { return s.ID == got.Seat }) {
		t.Fatalf("answered %+v, messages %+v, seats %+v", got, m, n.Seats())
	}
	eventuallyApp(t, "the agent's turn with the message", func() bool {
		return slices.ContainsFunc(runner.prompts(), func(p string) bool { return strings.Contains(p, "what now") })
	})
}

// waitsForChat waits until a call holds binding pid (App.discussWaiters).
func waitsForChat(t *testing.T, h *harness, pid string) {
	t.Helper()
	eventuallyApp(t, "a call holds the chat", func() bool {
		h.app.mu.Lock()
		defer h.app.mu.Unlock()
		return h.app.discussWaiters[pid] > 0
	})
}

// An invite into a chat the caller joined holds its binding from the start: an
// idle one is not removed under it.
func TestInviteHoldsItsChat(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &answerRunner{} })
	dir := repoDir(t)
	in := joinAs(t, h, map[string]any{"session_id": "s-1", "source": "claude", "folder": dir})
	if err := h.app.projects[in.Project].n.EndSession("s-1"); err != nil {
		t.Fatal(err)
	}
	mu := h.app.discussLock(in.Project)
	mu.Lock()
	unlock := sync.OnceFunc(mu.Unlock)
	defer unlock()
	done := make(chan int, 1)
	go func() {
		code, _ := h.do(t, http.MethodPost, "/invite", jsonOf(t, map[string]any{"session_id": "s-1", "source": "claude", "chat": in.Chat, "cwd": dir,
			"with": []string{"codex"}, "body": "q"}), nil)
		done <- code
	}()
	waitsForChat(t, h, in.Project)
	h.app.mu.Lock()
	removed := h.app.retireIdleLocalProjectLocked(time.Now())
	h.app.mu.Unlock()
	unlock()
	if code := <-done; removed || code != http.StatusOK || !hasBinding(h, in.Project) {
		t.Fatalf("removed %v, invite %d", removed, code)
	}
}

// While another call changes the seats of the chat an invite does nothing
// there, and a caller that call took the place of is told so.
func TestInviteOfEvictedCaller(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &answerRunner{} })
	dir := repoDir(t)
	in := joinAs(t, h, map[string]any{"session_id": "s-1", "source": "claude", "folder": dir})
	n := h.app.projects[in.Project].n
	fillSeats(t, n)
	if err := n.EndSession("s-1"); err != nil {
		t.Fatal(err)
	}
	mu := h.app.discussLock(in.Project)
	mu.Lock()
	unlock := sync.OnceFunc(mu.Unlock)
	defer unlock()
	done := make(chan string, 1)
	go func() {
		_, raw := h.do(t, http.MethodPost, "/invite", jsonOf(t, map[string]any{"session_id": "s-1", "source": "claude", "chat": in.Chat, "cwd": dir,
			"with": []string{"codex"}, "body": "q"}), nil)
		done <- raw
	}()
	waitsForChat(t, h, in.Project)
	_, err := n.JoinSeat("claude", "s-2")
	unlock()
	raw := <-done
	if err != nil || !strings.Contains(raw, `"not_joined"`) {
		t.Fatalf("the other join: %v; the invite: %s", err, raw)
	}
	if _, live := n.SessionLive("s-1"); live || len(posted(t, h, inviteResult{joinResult: in}, "q")) != 0 {
		t.Fatalf("left live %v", live)
	}
}

// Calls that come at once into a full chat take turns: a failed one gives back
// the place it took from a participant out of contact, one that succeeded
// keeps its own.
func TestInvitesAndJoinsAtOnce(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &answerRunner{} })
	atOnce := func(calls ...func()) {
		t.Helper()
		var wg sync.WaitGroup
		for _, c := range calls {
			wg.Go(c)
		}
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(time.Minute):
			t.Fatal("deadlock")
		}
	}
	for round := range 6 {
		dir := repoDir(t)
		gone := joinAs(t, h, map[string]any{"session_id": "gone", "source": "codex", "folder": dir})
		n := h.app.projects[gone.Project].n
		fillSeats(t, n)
		if err := n.EndSession("gone"); err != nil {
			t.Fatal(err)
		}
		before := n.Seats()
		var mu sync.Mutex
		codes := map[string]int{}
		call := func(path, sid string) func() {
			return func() {
				code, _ := h.do(t, http.MethodPost, path, jsonOf(t, map[string]any{"session_id": sid, "source": "claude", "folder": dir,
					"with": []string{"gemini"}, "body": "q"}), nil)
				mu.Lock()
				defer mu.Unlock()
				codes[sid] = code
			}
		}
		// Each needs two places and one can be made: all fail.
		var calls []func()
		for i := range 8 {
			calls = append(calls, call("/invite", "i-"+strconv.Itoa(round)+"-"+strconv.Itoa(i)))
		}
		atOnce(calls...)
		same := slices.EqualFunc(n.Seats(), before, func(a, b node.SeatView) bool { return a.ID == b.ID })
		for sid, code := range codes {
			if _, live := n.SessionLive(sid); code != http.StatusConflict || live || !same {
				t.Fatalf("%s: %d, live %v, seats %+v, were %+v", sid, code, live, n.Seats(), before)
			}
		}
		// Joins need one: exactly one of them gets it.
		for i := range 4 {
			calls = append(calls, call("/join", "j-"+strconv.Itoa(round)+"-"+strconv.Itoa(i)))
		}
		clear(codes)
		atOnce(calls...)
		joined := 0
		for sid, code := range codes {
			_, live := n.SessionLive(sid)
			if ok := code == http.StatusOK; ok != (n.JoinedSeat(sid) != "") || ok != live {
				t.Fatalf("%s: %d, live %v, seats %+v", sid, code, live, n.Seats())
			} else if ok {
				joined++
			}
		}
		seats := n.Seats()
		for _, s := range before[1:] {
			if !slices.ContainsFunc(seats, func(x node.SeatView) bool { return x.ID == s.ID }) {
				t.Fatalf("lost %+v", s)
			}
		}
		if joined != 1 || len(seats) != 8 {
			t.Fatalf("%d joined, seats %+v", joined, seats)
		}
	}
}
