package node

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fullOfJoined joins session s-1 (live) and maxSeats-1 sessions out of contact.
func fullOfJoined(t *testing.T, a *testNode, dir string) SeatView {
	t.Helper()
	me := joinLive(t, a, ProviderClaude, "s-1", dir)
	for i := range maxSeats - 1 {
		if _, err := a.JoinSeat(ProviderCodex, "gone-"+strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	return me
}

// Joining again, or a refused seat, takes nobody's place in a full chat; a gone
// seat with a message waiting keeps it, whoever comes.
func TestFullChatKeepsItsSeats(t *testing.T) {
	dir := t.TempDir()
	a := seatNode(t, t.TempDir(), dir, &seatLauncher{})
	me := fullOfJoined(t, a, dir)
	if again, err := a.JoinSeat(ProviderClaude, "s-1"); err != nil || again.ID != me.ID || len(a.Seats()) != maxSeats {
		t.Fatalf("joined again: %+v %v, %d seats", again, err, len(a.Seats()))
	}
	if _, err := a.AddSeat(SeatRequest{Provider: ProviderClaude, Label: "bad\nlabel"}); err == nil || len(a.Seats()) != maxSeats {
		t.Fatalf("a refused seat: %v, %d seats", err, len(a.Seats()))
	}
	chat, _ := a.NewProjectChat(nil)
	if _, err := a.SendRequest(SendRequest{ChatID: chat.ID, Body: "q", AuthorKind: AuthorHuman, AskSeats: []string{"all"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.JoinSeat(ProviderCodex, "new"); !errors.Is(err, ErrSeatLimit) || len(a.Seats()) != maxSeats {
		t.Fatalf("a seat with a message lost its place: %v, %d seats", err, len(a.Seats()))
	}
}

// The receipt is on disk before the message leaves the seat's queue, and a node
// that died between the two neither loses it nor delivers the message again.
func TestSeatReceiptBeforeRemoval(t *testing.T) {
	data, dir, p := t.TempDir(), t.TempDir(), newTestProject(t)
	a := seatNodeOf(t, p, data, dir, &seatLauncher{})
	s := joinLive(t, a, ProviderClaude, "s-1", dir)
	chat, _ := a.NewProjectChat(nil)
	id := mustAsk(t, a, chat.ID, s.ID)
	path := filepath.Join(data, "seats.json")
	queued, err := os.ReadFile(path) //nolint:gosec // G304: the test's own folder
	if err != nil || !strings.Contains(string(queued), id) {
		t.Fatalf("queue %s %v", queued, err)
	}
	a.chats.mu.Lock() // the receipt cannot be written yet
	done := make(chan struct{})
	go func() { defer close(done); a.seatAck("s-1", "", []string{id}, nil) }()
	time.Sleep(200 * time.Millisecond)
	now, err := os.ReadFile(path) //nolint:gosec // G304: the test's own folder
	a.chats.mu.Unlock()
	<-done
	if err != nil || !strings.Contains(string(now), id) {
		t.Fatalf("left the queue before its receipt: %s %v", now, err)
	}
	a.stop()
	if err := os.WriteFile(path, queued, 0o600); err != nil { // as after a crash in between
		t.Fatal(err)
	}
	b := seatNodeOf(t, p, data, dir, &seatLauncher{})
	if d := seatDeliveries(t, b, chat.ID, id)["Claude Code"]; d.State != SeatDeliveryDelivered {
		t.Fatalf("the receipt is lost: %+v", d)
	}
	if left := pendingIDs(seatByLabel(t, b, "Claude Code")); len(left) != 0 {
		t.Fatalf("delivered twice: %v", left)
	}
}

// A seat that left, or was removed, keeps a final failed delivery under its
// label, also after a restart; what it had read stays delivered.
func TestLeftSeatKeepsItsDelivery(t *testing.T) {
	data, dir, p := t.TempDir(), t.TempDir(), newTestProject(t)
	a := seatNodeOf(t, p, data, dir, &seatLauncher{})
	s := joinLive(t, a, ProviderClaude, "s-1", dir)
	chat, _ := a.NewProjectChat(nil)
	read, waits := mustAsk(t, a, chat.ID, s.ID), mustAsk(t, a, chat.ID, s.ID)
	a.seatAck("s-1", "", []string{read}, nil)
	raced, err := a.SendChat(ChatSend{ChatID: chat.ID, Body: "raced", AuthorKind: AuthorHuman, AskSeats: []string{s.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.RemoveSeat(s.ID); err != nil {
		t.Fatal(err)
	}
	if err := a.deliverToSeats(raced, ""); err != nil { // it left between the send and its queue
		t.Fatal(err)
	}
	check := func(n *testNode) {
		t.Helper()
		if d := seatDeliveries(t, n, chat.ID, read)["Claude Code"]; d.State != SeatDeliveryDelivered {
			t.Fatalf("read: %+v", d)
		}
		for _, id := range []string{waits, raced.ID} {
			if d := seatDeliveries(t, n, chat.ID, id)["Claude Code"]; d.State != SeatDeliveryFailed || !strings.Contains(d.Reason, "вышел из чата") {
				t.Fatalf("waiting: %+v", d)
			}
		}
	}
	check(a)
	a.stop()
	check(seatNodeOf(t, p, data, dir, &seatLauncher{}))
}

// A subagent of a joined session writes as itself: its reply neither answers nor
// acknowledges what the seat was asked, and it never asks its own session.
func TestSubagentIsNotItsJoinedSession(t *testing.T) {
	dir := t.TempDir()
	a := seatNode(t, t.TempDir(), dir, &seatLauncher{})
	s := joinLive(t, a, ProviderClaude, "s-1", dir)
	chat, _ := a.NewProjectChat(nil)
	id := mustAsk(t, a, chat.ID, s.ID)
	sub := SendRequest{ChatID: chat.ID, Body: "a", ReplyTo: id, SessionID: "s-1", AgentID: "sub", AuthorKind: AuthorAgent}
	r, err := a.SendRequest(sub)
	if err != nil || r.Agent == nil || r.Agent.Seat != "" || r.Agent.Provider != ProviderClaude || r.AuthorKind != AuthorAgent {
		t.Fatalf("a subagent's reply: %+v by %+v, %v", r, r.Agent, err)
	}
	if _, err := a.Ack("", AckRequest{IDs: []string{id}, SessionID: "s-1", AgentID: "sub"}); err != nil {
		t.Fatal(err)
	}
	if d := seatDeliveries(t, a, chat.ID, id)["Claude Code"]; d.State != SeatDeliveryQueued {
		t.Fatalf("a subagent acknowledged for its session: %+v", d)
	}
	sub.ReplyTo, sub.AskSeats = "", []string{"all"}
	if m, err := a.SendRequest(sub); err != nil || len(m.AskSeats) != 0 {
		t.Fatalf("a subagent asked its own session: %+v %v", m.AskSeats, err)
	}
	if got, err := a.DiscussSeat(ProviderClaude, chat.ID, sub); err != nil || got != "" {
		t.Fatalf("a subagent discusses with its own session: %q %v", got, err)
	}
	sub.ReplyTo, sub.AskSeats, sub.AgentID = id, nil, ""
	if r, err := a.SendRequest(sub); err != nil || r.Agent == nil || r.Agent.Seat != s.ID {
		t.Fatalf("the session's own reply: %+v %v", r.Agent, err)
	}
	if d := seatDeliveries(t, a, chat.ID, id)["Claude Code"]; d.State != SeatDeliveryDelivered {
		t.Fatalf("the session answered: %+v", d)
	}
}

// A wait lasts over a restart of its node, and lapses when its caller never
// comes for the answer.
func TestWaitOutlivesItsNode(t *testing.T) {
	data, dir, p, book := t.TempDir(), t.TempDir(), newTestProject(t), NewWaitBook()
	a := seatNodeOf(t, p, data, dir, &seatLauncher{})
	a.SetWaits(book)
	claude, codex := joinLive(t, a, ProviderClaude, "s-1", dir), joinLive(t, a, ProviderCodex, "t-1", dir)
	chat, _ := a.NewProjectChat(nil)
	// Its subagent asks: the session waits for it all the same.
	q, err := a.SendRequest(SendRequest{ChatID: chat.ID, Body: "q", SessionID: "s-1", AgentID: "sub", AuthorKind: AuthorAgent, AskSeats: []string{codex.ID}})
	if err != nil {
		t.Fatal(err)
	}
	a.ExpectReply(q, time.Minute)
	a.stop()
	b := seatNodeOf(t, p, data, dir, &seatLauncher{})
	b.SetWaits(book)
	pick := func() string {
		t.Helper()
		id, err := b.DiscussSeat(ProviderClaude, chat.ID, SendRequest{ChatID: chat.ID, Body: "q", SessionID: "t-1", AuthorKind: AuthorAgent})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	if got := pick(); got != "" {
		t.Fatalf("the waiting session is asked back: %s", got)
	}
	book.mu.Lock()
	book.m[claude.SessionID][0].until = time.Now().Add(-time.Second)
	book.mu.Unlock()
	if got := pick(); got != claude.ID {
		t.Fatalf("a wait nobody holds: %q", got)
	}
}

// Whoever sees a message gone from a seat's queue sees its lease acked too, also
// when the node died between the receipt and the rest.
func TestSeatLeaseBeforeRemoval(t *testing.T) {
	data, dir, p := t.TempDir(), t.TempDir(), newTestProject(t)
	a := seatNodeOf(t, p, data, dir, &seatLauncher{})
	s := joinLive(t, a, ProviderClaude, "s-1", dir)
	chat, _ := a.NewProjectChat(nil)
	id, now := mustAsk(t, a, chat.ID, s.ID), time.Now()
	if ok, err := a.leases.take(id, s.ID, seatOwner(s.ID), ViaSeat, "", now.Add(time.Hour), now); !ok || err != nil {
		t.Fatal(ok, err)
	}
	files := map[string][]byte{}
	for _, f := range []string{"seats.json", leaseFile} {
		raw, err := os.ReadFile(filepath.Join(data, f)) //nolint:gosec // G304: the test's own folder
		if err != nil {
			t.Fatal(err)
		}
		files[f] = raw
	}
	a.leases.mu.Lock() // the lease cannot end yet
	done := make(chan struct{})
	go func() { defer close(done); a.seatAck("", s.ID, []string{id}, nil) }()
	time.Sleep(200 * time.Millisecond)
	queue, err := os.ReadFile(filepath.Join(data, "seats.json")) //nolint:gosec // G304: the test's own folder
	a.leases.mu.Unlock()
	<-done
	if err != nil || !strings.Contains(string(queue), id) {
		t.Fatalf("left the queue before its lease ended: %s %v", queue, err)
	}
	a.stop()
	for f, raw := range files { // as after a crash right after the receipt
		if err := os.WriteFile(filepath.Join(data, f), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	b := seatNodeOf(t, p, data, dir, &seatLauncher{})
	if l, ok := b.leases.get(leaseKey(s.ID, id)); !ok || l.State != LeaseAcked || len(seatByLabel(t, b, "Claude Code").Pending) != 0 {
		t.Fatalf("after the restart: %+v, pending %v", l, pendingIDs(seatByLabel(t, b, "Claude Code")))
	}
}

// A reply that only informs a seat has no receipt: its acked lease says it was
// taken when the node died before the queue was saved, now and once the lease
// is dropped.
func TestInformedSeatNotToldTwice(t *testing.T) {
	data, dir, p := t.TempDir(), t.TempDir(), newTestProject(t)
	a := seatNodeOf(t, p, data, dir, &seatLauncher{})
	joinLive(t, a, ProviderClaude, "s-1", dir)
	codex := joinLive(t, a, ProviderCodex, "t-1", dir)
	chat, _ := a.NewProjectChat(nil)
	q, err := a.SendRequest(SendRequest{ChatID: chat.ID, Body: "q", SessionID: "s-1", AuthorKind: AuthorAgent, AskSeats: []string{codex.ID}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := a.SendRequest(SendRequest{ChatID: chat.ID, Body: "a", ReplyTo: q.ID, SessionID: "t-1", AuthorKind: AuthorAgent})
	if err != nil {
		t.Fatal(err)
	}
	claude, now := seatByLabel(t, a, "Claude Code"), time.Now()
	if got := pendingIDs(claude); len(got) != 1 || got[0] != r.ID || len(r.AskSeats) != 0 {
		t.Fatalf("pending %v, the reply is %s asking %v", got, r.ID, r.AskSeats)
	}
	if ok, err := a.leases.take(r.ID, claude.ID, "s-1", ViaInbox, "", now.Add(time.Hour), now); !ok || err != nil {
		t.Fatal(ok, err)
	}
	path := filepath.Join(data, "seats.json")
	queued, err := os.ReadFile(path) //nolint:gosec // G304: the test's own folder
	if err != nil {
		t.Fatal(err)
	}
	a.seatAck("s-1", "", []string{r.ID}, nil)
	a.stop()
	if err := os.WriteFile(path, queued, 0o600); err != nil { // as after a crash in between
		t.Fatal(err)
	}
	b := seatNodeOf(t, p, data, dir, &seatLauncher{})
	if err := b.leases.prune(now.Add(leaseKeep+time.Hour), func(string) bool { return true }); err != nil {
		t.Fatal(err)
	}
	if left := pendingIDs(seatByLabel(t, b, "Claude Code")); len(left) != 0 {
		t.Fatalf("delivered twice: %v", left)
	}
}

// Several seats are added all or none, and never in place of one to keep; a
// call taken back gives the evicted seat its place again, on disk too.
func TestAddSeatsAllOrNone(t *testing.T) {
	data, dir := t.TempDir(), t.TempDir()
	a := seatNode(t, data, dir, &seatLauncher{})
	me := joinLive(t, a, ProviderClaude, "s-1", dir)
	gone, err := a.JoinSeat(ProviderCodex, "gone")
	if err != nil {
		t.Fatal(err)
	}
	req := SeatRequest{Provider: ProviderCodex, Defer: true}
	if _, err := a.AddSeats(slices.Repeat([]SeatRequest{req}, maxSeats-2), nil); err != nil {
		t.Fatal(err)
	}
	before := a.SeatSessions()
	for what, try := range map[string]func() error{
		"two for one place": func() error { _, err := a.AddSeats([]SeatRequest{req, req}, nil); return err },
		"a kept seat":       func() error { _, err := a.AddSeats([]SeatRequest{req}, []string{gone.ID}); return err },
	} {
		if err := try(); !errors.Is(err, ErrSeatLimit) || a.JoinedSeat("gone") != gone.ID || len(a.Seats()) != maxSeats {
			t.Fatalf("%s: %v, %+v", what, err, a.Seats())
		}
	}
	ids, err := a.AddSeats([]SeatRequest{req}, []string{me.ID})
	if err != nil || a.JoinedSeat("gone") != "" {
		t.Fatalf("one place: %v, %+v", err, a.Seats())
	}
	if err := a.UndoSeat(ids[0]); err != nil || a.JoinedSeat("gone") != gone.ID || !slices.Equal(a.SeatSessions(), before) || a.Seats()[1].Label != gone.Label {
		t.Fatalf("taken back: %v, %+v", err, a.Seats())
	}
	if raw, err := os.ReadFile(filepath.Join(data, "seats.json")); err != nil || !strings.Contains(string(raw), gone.ID) { //nolint:gosec // G304: the test's own folder
		t.Fatalf("on disk: %s %v", raw, err)
	}
}

// An idle Codex session that took none of its wakes waits for its person.
func TestSpentWakesNeedAPerson(t *testing.T) {
	dir := t.TempDir()
	a := seatNode(t, t.TempDir(), dir, &seatLauncher{})
	joinLive(t, a, ProviderCodex, "x-1", dir)
	a.sess.mu.Lock()
	s := a.sess.sessions["x-1"]
	s.Wake, s.Idle = WakeQueue, true
	a.sess.mu.Unlock()
	if !a.AnswersAlone("x-1") {
		t.Fatal("a session the queue wakes")
	}
	a.sess.mu.Lock()
	s.Woken, s.Wakes, s.WokeAt = true, maxIdleWakes+maxStaleWakes, time.Now().Add(-queuedOwnerMax)
	a.sess.mu.Unlock()
	if a.AnswersAlone("x-1") {
		t.Fatal("nothing wakes it any more")
	}
}
