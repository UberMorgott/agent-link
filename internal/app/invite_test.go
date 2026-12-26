package app

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/UberMorgott/agent-link/internal/node"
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
