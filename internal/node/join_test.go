package node

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func joinLive(t *testing.T, n *testNode, provider, sid, dir string) SeatView {
	t.Helper()
	s, err := n.JoinSeat(provider, sid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.RegisterSession(SessionRequest{SessionID: sid, Provider: provider, Folder: dir}); err != nil {
		t.Fatal(err)
	}
	return s
}

// seatDeliveries is the seat delivery states of message id by label, with reasons.
func seatDeliveries(t *testing.T, n *testNode, chat, id string) map[string]SeatDelivery {
	t.Helper()
	msgs, err := n.ChatMessages(chat, 0, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]SeatDelivery{}
	for _, m := range msgs {
		if m.ID == id {
			for _, d := range m.SeatDelivery {
				out[d.Label] = d
			}
		}
	}
	return out
}

// Joining twice is one seat; two sessions are two seats; a session of a
// managed seat does not join; a full chat drops a gone joined seat only.
func TestJoinSeatOncePerSession(t *testing.T) {
	l := &seatLauncher{}
	dir := t.TempDir()
	a := seatNode(t, t.TempDir(), dir, l)
	one := joinLive(t, a, ProviderClaude, "s-1", dir)
	again, err := a.JoinSeat(ProviderClaude, "s-1")
	if err != nil || again.ID != one.ID || len(a.Seats()) != 1 || !one.Joined || one.Label != "Claude Code" {
		t.Fatalf("joined %+v, again %+v %v", one, again, err)
	}
	if two := joinLive(t, a, ProviderClaude, "s-2", dir); two.Label != "Claude Code 2" {
		t.Fatalf("second session %+v", two)
	}
	if g := joinLive(t, a, "gemini", "conv", dir); g.Label != "Gemini" || g.Provider != ProviderAgy {
		t.Fatalf("gemini %+v", g)
	}
	if _, err := a.AddSeat(SeatRequest{Provider: ProviderClaude}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "managed session", func() bool { return seatByLabel(t, a, "Claude").SessionID != "" })
	if _, err := a.JoinSeat(ProviderClaude, seatByLabel(t, a, "Claude").SessionID); !errors.Is(err, ErrSessionManaged) {
		t.Fatalf("a managed seat's session joined: %v", err)
	}
	for _, sid := range []string{"gone", "x-1", "x-2", "x-3"} {
		if _, err := a.JoinSeat(ProviderCodex, sid); err != nil {
			t.Fatal(err)
		}
		if sid != "gone" {
			joinLive(t, a, ProviderCodex, sid, dir)
		}
	}
	if _, err := a.JoinSeat(ProviderCodex, "x-4"); err != nil || len(a.Seats()) != maxSeats || a.JoinedSeat("gone") != "" {
		t.Fatalf("full chat: %v, seats %+v", err, a.Seats())
	}
	joinLive(t, a, ProviderCodex, "x-4", dir)
	if _, err := a.JoinSeat(ProviderCodex, "x-5"); !errors.Is(err, ErrSeatLimit) {
		t.Fatalf("a live seat was dropped: %v", err)
	}
}

// Leaving keeps the person's own Codex thread: only managed threads are archived.
func TestJoinedCodexThreadNotArchived(t *testing.T) {
	l := &seatLauncher{}
	dir := t.TempDir()
	a := seatNode(t, t.TempDir(), dir, l)
	mine := joinLive(t, a, ProviderCodex, "own-thread", dir)
	if err := a.RemoveSeat(mine.ID); err != nil {
		t.Fatal(err)
	}
	joinLive(t, a, ProviderCodex, "own-thread", dir)
	if err := a.Leave(); err != nil {
		t.Fatal(err)
	}
	waitArchives(t, a)
	if got := l.archivedAll(); len(got) != 0 {
		t.Fatalf("archived %v", got)
	}
}

// A joined seat is never run headless: not when due, started by a person, past
// the turn gate, with its session's TTL over, nor after a restart. Its message
// waits with a reason and its status is closed.
func TestJoinedSeatNeverRunsHeadless(t *testing.T) {
	l := &seatLauncher{}
	data, dir, p := t.TempDir(), t.TempDir(), newTestProject(t)
	a := seatNodeOf(t, p, data, dir, l)
	a.SetTurnGate(NewTurnGate(1))
	s := joinLive(t, a, ProviderClaude, "s-1", dir)
	chat, _ := a.NewProjectChat(nil)
	if err := a.EndSession("s-1"); err != nil {
		t.Fatal(err)
	}
	m, err := a.SendRequest(SendRequest{ChatID: chat.ID, Body: "q", AuthorKind: AuthorHuman, AskSeats: []string{"all"}})
	if err != nil {
		t.Fatal(err)
	}
	check := func(n *testNode, when string) {
		t.Helper()
		n.seatsDue(t.Context(), time.Now().Add(time.Hour))
		if v, err := n.StartSeat(s.ID, true); err != nil || v.Status != SeatOffline || len(v.Pending) != 1 {
			t.Fatalf("%s: start %+v %v", when, v, err)
		}
		if n.seatTurn(context.Background(), l, s.ID, false, false) {
			t.Fatalf("%s: a turn ran", when)
		}
		if !n.WaitSeatTurns(5*time.Second) || len(l.all()) != 0 {
			t.Fatalf("%s: ran %+v", when, l.all())
		}
		if d := seatDeliveries(t, n, chat.ID, m.ID)["Claude Code"]; d.State != SeatDeliveryQueued || !strings.Contains(d.Reason, "не на связи") {
			t.Fatalf("%s: delivery %+v", when, d)
		}
	}
	check(a, "ended")
	if _, err := a.RegisterSession(SessionRequest{SessionID: "s-1", Provider: ProviderClaude, Folder: dir, TTLSec: 1}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1100 * time.Millisecond)
	check(a, "expired")
	a.stop()
	check(seatNodeOf(t, p, data, dir, l), "restarted")
}

// A person asks everyone: each joined session gets the message, its answer
// goes to the chat and asks nobody, and the delivery follows the receipts.
func TestJoinedSeatsAnswerAll(t *testing.T) {
	l := &seatLauncher{}
	dir := t.TempDir()
	a := seatNode(t, t.TempDir(), dir, l)
	joinLive(t, a, ProviderClaude, "s-1", dir)
	joinLive(t, a, ProviderCodex, "t-1", dir)
	chat, _ := a.NewProjectChat(nil)
	q, err := a.SendRequest(SendRequest{ChatID: chat.ID, Body: "hello all", AuthorKind: AuthorHuman, AskSeats: []string{"all"}})
	if err != nil || len(q.AskSeats) != 2 {
		t.Fatalf("ask %+v %v", q, err)
	}
	for _, sid := range []string{"s-1", "t-1"} {
		p, err := a.UnreadFor(dir, sid, "", 10)
		if err != nil || len(p.Messages) != 1 || p.Messages[0].ID != q.ID || !p.Messages[0].AsksYou {
			t.Fatalf("%s sees %+v %v", sid, p.Messages, err)
		}
	}
	if _, err := a.Ack("", AckRequest{IDs: []string{q.ID}, SessionID: "s-1"}); err != nil {
		t.Fatal(err)
	}
	d := seatDeliveries(t, a, chat.ID, q.ID)
	if d["Claude Code"].State != SeatDeliveryDelivered || d["Codex"].State != SeatDeliveryQueued || d["Codex"].Reason == "" {
		t.Fatalf("after one receipt %+v", d)
	}
	for _, sid := range []string{"s-1", "t-1"} { // t-1 read it itself: its answer is the receipt
		r, err := a.SendRequest(SendRequest{ChatID: chat.ID, Body: "hi", ReplyTo: q.ID, SessionID: sid, AuthorKind: AuthorAgent})
		if err != nil || len(r.AskSeats) != 0 || len(r.Responders) != 0 || r.Agent == nil || r.Agent.Seat == "" {
			t.Fatalf("answer %+v %v", r, err)
		}
	}
	if d = seatDeliveries(t, a, chat.ID, q.ID); d["Codex"].State != SeatDeliveryDelivered {
		t.Fatalf("after the answers %+v", d)
	}
	for _, s := range a.Seats() {
		if len(s.Pending) != 0 {
			t.Fatalf("an answer to all asked %s: %+v", s.Label, s.Pending)
		}
	}
	// One session asks the others: itself is left out, the answer comes back.
	ask, err := a.SendRequest(SendRequest{ChatID: chat.ID, Body: "and you?", SessionID: "s-1", AuthorKind: AuthorAgent, AskSeats: []string{"all"}})
	if err != nil || !slices.Equal(ask.AskSeats, []string{a.JoinedSeat("t-1")}) || ask.AutoDepth == 0 {
		t.Fatalf("agent asks all %+v %v", ask, err)
	}
	r, err := a.SendRequest(SendRequest{ChatID: chat.ID, Body: "fine", ReplyTo: ask.ID, SessionID: "t-1", AuthorKind: AuthorAgent})
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := a.UnreadFor(dir, "s-1", "", 10); len(p.Messages) != 1 || p.Messages[0].ID != r.ID || p.Messages[0].AsksYou {
		t.Fatalf("the asker sees %+v", p.Messages)
	}
	// Attempts exhausted: failed, until a receipt after all.
	seat, more := a.JoinedSeat("t-1"), mustAsk(t, a, chat.ID, "Codex")
	a.leases.mu.Lock()
	a.leases.m[leaseKey(seat, more)] = &Lease{ID: more, Seat: seat, State: LeaseFailed, Failed: true}
	a.leases.mu.Unlock()
	if d = seatDeliveries(t, a, chat.ID, more); d["Codex"].State != SeatDeliveryFailed || d["Codex"].Reason == "" {
		t.Fatalf("failed lease %+v", d)
	}
}
func mustAsk(t *testing.T, n *testNode, chat, seat string) string {
	t.Helper()
	m, err := n.SendRequest(SendRequest{ChatID: chat, Body: "more", AuthorKind: AuthorHuman, AskSeats: []string{seat}})
	if err != nil {
		t.Fatal(err)
	}
	return m.ID
}

// A discuss asks a joined session first, never the asker nor one that waits
// upstream in the same chain (A asks B, B must not ask A back); several are
// named instead of guessed.
func TestDiscussSeatPrefersJoined(t *testing.T) {
	l := &seatLauncher{}
	dir := t.TempDir()
	a := seatNode(t, t.TempDir(), dir, l)
	managed, _ := addSeats(t, a)
	chat, _ := a.NewProjectChat(nil)
	from := func(sid string) SendRequest {
		return SendRequest{ChatID: chat.ID, Body: "q", SessionID: sid, AuthorKind: AuthorAgent}
	}
	pick := func(provider, sid string) string {
		t.Helper()
		id, err := a.DiscussSeat(provider, chat.ID, from(sid))
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	if got := pick(ProviderClaude, "nobody"); got != managed.ID {
		t.Fatalf("nobody joined: %s", got)
	}
	claude := joinLive(t, a, ProviderClaude, "s-1", dir)
	codex := joinLive(t, a, ProviderCodex, "t-1", dir)
	if got := pick(ProviderClaude, "t-1"); got != claude.ID {
		t.Fatalf("joined session not preferred: %s", got)
	}
	ask := from("s-1")
	ask.AskSeats = []string{codex.ID}
	q, err := a.SendRequest(ask)
	if err != nil {
		t.Fatal(err)
	}
	done := a.WaitForReply(q)
	if got := pick(ProviderClaude, "t-1"); got != managed.ID {
		t.Fatalf("B asks waiting A back: %s", got)
	}
	done()
	if got := pick(ProviderClaude, "t-1"); got != claude.ID {
		t.Fatalf("A waits no more: %s", got)
	}
	joinLive(t, a, ProviderClaude, "s-2", dir)
	var several *SeveralJoinedError
	if _, err := a.DiscussSeat(ProviderClaude, chat.ID, from("t-1")); !errors.As(err, &several) || !slices.Equal(several.Labels, []string{"Claude Code", "Claude Code 2"}) {
		t.Fatalf("several joined: %v", err)
	}
	if got := pick(ProviderClaude, "s-1"); got == claude.ID || got == managed.ID {
		t.Fatalf("a session asks its own kind: %s", got)
	}
}
