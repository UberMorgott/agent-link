package node

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// seatPass runs one seatsDue at now and waits for the turn it starts.
func seatPass(t *testing.T, a *testNode, l *seatLauncher, now time.Time) LaunchSpec {
	t.Helper()
	before := len(l.all())
	a.seatsDue(context.Background(), now)
	eventually(t, "the seat's turn", func() bool {
		return len(l.all()) > before && seatByLabel(t, a, "Codex").Status != SeatRunning
	})
	return l.all()[before]
}

// Asks that wait together get a turn and an answer each, in their order: one
// final answer is never the reply to two of them, nor do chats mix. A message
// that only informs the seat rides along with its chat's next ask.
func TestSeatTurnTakesOneAsk(t *testing.T) {
	l := &seatLauncher{}
	a := seatNode(t, t.TempDir(), t.TempDir(), l)
	claude, codex := addSeats(t, a)
	chatA, chatB := newChat(t, a), newChat(t, a)
	// inform posts body for codex to read: claude's reply to a message of it.
	inform := func(chat, body string) {
		t.Helper()
		q, err := a.SendRequest(SendRequest{ChatID: chat, Body: "question of codex", Seat: codex.ID})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.SendRequest(SendRequest{ChatID: chat, Body: body, ReplyTo: q.ID, Seat: claude.ID}); err != nil {
			t.Fatal(err)
		}
	}
	asks := []Message{askSeat(t, a, chatA, codex.ID, "ask-A1"), askSeat(t, a, chatB, codex.ID, "ask-B1"), askSeat(t, a, chatA, codex.ID, "ask-A2")}
	inform(chatA, "info-A")
	inform(chatB, "info-B")
	if p := seatByLabel(t, a, "Codex").Pending; len(p) != 5 || p[3].Ask || p[4].Ask {
		t.Fatalf("pending %+v", p)
	}
	carried := func(prompt string) (out []string) {
		for _, b := range []string{"ask-A1", "ask-B1", "ask-A2", "info-A", "info-B"} {
			if strings.Contains(prompt, b) {
				out = append(out, b)
			}
		}
		return out
	}
	l.set(nil, func(spec LaunchSpec) {
		// The hooks and tools of the turn's session are not given the other asks.
		p, err := a.UnreadFor("", seatByLabel(t, a, "Codex").SessionID, "", 10)
		if err != nil || slices.ContainsFunc(p.Messages, func(m UnreadMessage) bool { return m.AsksYou }) {
			t.Errorf("unread in the turn %+v %v", p.Messages, err)
		}
		spec.Answer("answer to " + strings.Join(carried(spec.Prompt), "+"))
	})
	for i, want := range [][]string{{"ask-A1"}, {"ask-B1", "info-B"}, {"ask-A2", "info-A"}} {
		if got := carried(seatPass(t, a, l, time.Now()).Prompt); !slices.Equal(got, want) {
			t.Fatalf("turn %d carries %v, want %v", i+1, got, want)
		}
	}
	for i, want := range []string{"answer to ask-A1", "answer to ask-B1+info-B", "answer to ask-A2+info-A"} {
		if got := replies(t, a, asks[i].ChatID, asks[i].ID); len(got) != 1 || got[0].Body != want {
			t.Fatalf("replies to %s: %+v", asks[i].Body, got)
		}
	}
	if p := seatByLabel(t, a, "Codex").Pending; len(p) != 0 {
		t.Fatalf("still pending %+v", p)
	}
}

// An ask whose lease failed, or whose turn gave no reply, holds up no other
// ask, and a discuss that waits for the other is not told it got no reply.
func TestSeatUnansweredAskStarvesNone(t *testing.T) {
	l := &seatLauncher{}
	a := seatNode(t, t.TempDir(), t.TempDir(), l)
	_, codex := addSeats(t, a)
	chat := newChat(t, a)
	failed, mute, good := askSeat(t, a, chat, codex.ID, "ask-failed"), askSeat(t, a, chat, codex.ID, "ask-mute"), askSeat(t, a, chat, codex.ID, "ask-good")
	now := time.Now()
	if ok, err := a.leases.take(failed.ID, codex.ID, seatOwner(codex.ID), ViaSeat, "", now.Add(time.Hour), now); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if err := a.leases.fail(seatOwner(codex.ID), []string{failed.ID}, "restart", now); err != nil {
		t.Fatal(err)
	}
	l.set(nil, func(spec LaunchSpec) {
		if strings.Contains(spec.Prompt, "ask-mute") {
			spec.Answer("")
			return
		}
		spec.Answer("good answer")
	})
	seatPass(t, a, l, now)
	deadline := time.Now().Add(10 * time.Minute)
	if st := a.SeatAsk(codex.ID, mute.ID, deadline); !st.Stuck {
		t.Fatalf("the unanswered ask %+v", st)
	}
	if st := a.SeatAsk(codex.ID, good.ID, deadline); st.Stuck {
		t.Fatalf("the ask that waits for its turn %+v", st)
	}
	seatPass(t, a, l, seatByLabel(t, a, "Codex").RetryAt.Add(time.Second))
	if got := replies(t, a, chat, good.ID); len(got) != 1 || got[0].Body != "good answer" {
		t.Fatalf("replies %+v", got)
	}
	if got := pendingIDs(seatByLabel(t, a, "Codex")); !slices.Equal(got, []string{failed.ID, mute.ID}) {
		t.Fatalf("pending %v", got)
	}
}

// An ask whose turn gave no reply goes once behind what waits then: with a new
// ask before every turn it still gets its next try, also after a restart.
func TestSeatUnansweredAskRetriedAmongNew(t *testing.T) {
	p, data, dir, l := newTestProject(t), t.TempDir(), t.TempDir(), &seatLauncher{}
	a := seatNodeOf(t, p, data, dir, l)
	_, codex := addSeats(t, a)
	chat := newChat(t, a)
	during := func(spec LaunchSpec) {
		if !strings.Contains(spec.Prompt, "ask-mute") {
			spec.Answer("answer")
			return
		}
		spec.Answer("")
	}
	l.set(nil, during)
	mute, old := askSeat(t, a, chat, codex.ID, "ask-mute"), askSeat(t, a, chat, codex.ID, "ask-old")
	seatPass(t, a, l, time.Now())
	var saved []*Seat
	if err := readJSON(a.seats.path, &saved); err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(saved, func(s *Seat) bool { return s.ID == codex.ID })
	if got := pendingIDs(SeatView{Seat: *saved[i]}); !slices.Equal(got, []string{old.ID, mute.ID}) {
		t.Fatalf("saved order %v", got)
	}
	for i, want := range []string{"ask-old", "ask-mute", "ask-new-0", "ask-new-1", "ask-mute"} {
		askSeat(t, a, chat, codex.ID, fmt.Sprintf("ask-new-%d", i))
		if got := seatPass(t, a, l, time.Now()).Prompt; !strings.Contains(got, want) {
			t.Fatalf("turn %d is not for %s: %s", i+2, want, got)
		}
	}
}

// Asks without a reply spend their own tries, not the seat's: a good ask
// queued behind more of them than seatRetry has tries still runs, then each of
// them until its lease is spent; only then does the seat wait for a person. A
// provider failure among them is the seat's first.
func TestSeatUnansweredAsksTripNoBreaker(t *testing.T) {
	l := &seatLauncher{}
	a := seatNode(t, t.TempDir(), t.TempDir(), l)
	_, codex := addSeats(t, a)
	chat := newChat(t, a)
	var mutes []string
	for i := range len(seatRetry) + 1 {
		mutes = append(mutes, askSeat(t, a, chat, codex.ID, fmt.Sprintf("ask-mute-%d", i)).ID)
	}
	good := askSeat(t, a, chat, codex.ID, "ask-good")
	during := func(spec LaunchSpec) {
		if strings.Contains(spec.Prompt, "ask-good") {
			spec.Answer("good answer")
			return
		}
		spec.Answer("")
	}
	l.set(nil, during)
	next := func() { seatPass(t, a, l, seatByLabel(t, a, "Codex").RetryAt.Add(time.Second)) }
	for i := range mutes {
		next()
		s := seatByLabel(t, a, "Codex")
		if d := s.RetryAt.Sub(s.LastTurn); s.Status == SeatNeedsHuman || d < seatRetry[0]-time.Second || d > seatRetry[0]+time.Second {
			t.Fatalf("after unanswered ask %d: retry after %v, %+v", i+1, d, s)
		}
	}
	l.set(errors.New("boom"), nil)
	next()
	if s := seatByLabel(t, a, "Codex"); s.Fails != 1 || s.Status == SeatNeedsHuman {
		t.Fatalf("after the first provider failure %+v", s)
	}
	l.set(nil, during)
	next()
	if got := replies(t, a, chat, good.ID); len(got) != 1 || got[0].Body != "good answer" {
		t.Fatalf("replies %+v", got)
	}
	for range (maxLeaseAttempts - 1) * len(mutes) {
		if s := seatByLabel(t, a, "Codex"); s.Status == SeatNeedsHuman {
			t.Fatalf("waits for a person too early: %+v", s)
		}
		next()
	}
	if s := seatByLabel(t, a, "Codex"); s.Status != SeatNeedsHuman || len(s.Pending) != len(mutes) {
		t.Fatalf("with every ask spent %+v", s)
	}
	for _, id := range mutes {
		if v, _ := a.leases.get(leaseKey(codex.ID, id)); !v.Failed || v.Attempts != maxLeaseAttempts {
			t.Fatalf("lease %+v", v)
		}
	}
}

// A seat that sent its reply before its launcher failed is not run again for
// that ask, however its turn ended.
func TestSeatRepliedBeforeFailureNotRetried(t *testing.T) {
	l := &seatLauncher{}
	a := seatNode(t, t.TempDir(), t.TempDir(), l)
	_, codex := addSeats(t, a)
	chat := newChat(t, a)
	m, open := askSeat(t, a, chat, codex.ID, "ask-replied"), askSeat(t, a, chat, codex.ID, "ask-open")
	l.set(errors.New("boom"), func(LaunchSpec) {
		if _, err := a.SendRequest(SendRequest{ChatID: chat, ReplyTo: m.ID, Body: "own reply", AuthorKind: AuthorAgent, Seat: codex.ID}); err != nil {
			t.Error(err)
		}
	})
	seatPass(t, a, l, time.Now())
	if s := seatByLabel(t, a, "Codex"); !slices.Equal(pendingIDs(s), []string{open.ID}) || s.Fails != 1 {
		t.Fatalf("after the failed turn %+v", s)
	}
	if v, _ := a.leases.get(leaseKey(codex.ID, m.ID)); v.State != LeaseAcked {
		t.Fatalf("lease %+v", v)
	}
}

// The node died with a turn that had replied to its ask: the restart finds
// the reply and acknowledges that ask, and nothing else: not one another seat
// replied to, not one without a reply.
func TestSeatRepliedBeforeRestartAcked(t *testing.T) {
	p, data, dir := newTestProject(t), t.TempDir(), t.TempDir()
	a := seatNodeOf(t, p, data, dir, &seatLauncher{})
	claude, codex := addSeats(t, a)
	chat := newChat(t, a)
	owner, now := seatOwner(codex.ID), time.Now()
	var asks []Message
	for _, body := range []string{"replied running", "replied leased", "other seat replied", "open"} {
		m := askSeat(t, a, chat, codex.ID, body)
		if ok, err := a.leases.take(m.ID, codex.ID, owner, ViaSeat, "", now.Add(time.Hour), now); !ok || err != nil {
			t.Fatal(ok, err)
		}
		if body != "replied leased" {
			if _, err := a.leases.start(owner, "", "", []string{m.ID}, now); err != nil {
				t.Fatal(err)
			}
		}
		asks = append(asks, m)
	}
	for i, seat := range []string{codex.ID, codex.ID, claude.ID} {
		if _, err := a.SendRequest(SendRequest{ChatID: chat, ReplyTo: asks[i].ID, Body: "reply", AuthorKind: AuthorAgent, Seat: seat}); err != nil {
			t.Fatal(err)
		}
	}
	a.stop()
	b := newProjectNodeAt(t, "morgott", p, data, listen(t), nil)
	if got := pendingIDs(seatByLabel(t, b, "Codex")); !slices.Equal(got, []string{asks[2].ID, asks[3].ID}) {
		t.Fatalf("pending after the restart %v", got)
	}
	for i, want := range []string{LeaseAcked, LeaseAcked, LeaseFailed, LeaseFailed} {
		if l, _ := b.leases.get(leaseKey(codex.ID, asks[i].ID)); l.State != want {
			t.Fatalf("lease of %q %+v, want %s", asks[i].Body, l, want)
		}
	}
}

// The owner clears the chat, more than once, between an ask and the seat's own
// reply, which lands in the open chat: the ask is done all the same, whether
// the turn succeeds (no second answer), fails or dies with the node.
func TestSeatReplyAfterClearCounts(t *testing.T) {
	for _, end := range []string{"success", "failure", "restart"} {
		t.Run(end, func(t *testing.T) {
			p, data, dir, l := newTestProject(t), t.TempDir(), t.TempDir(), &seatLauncher{}
			a := seatNodeOf(t, p, data, dir, l)
			claude, codex := addSeats(t, a)
			m := askSeat(t, a, newChat(t, a), codex.ID, "ask")
			open := askSeat(t, a, m.ChatID, codex.ID, "ask another seat replies to")
			clearAndReply := func() {
				for range 2 {
					if _, err := a.ArchiveChat(""); err != nil {
						t.Error(err)
					}
				}
				for id, seat := range map[string]string{m.ID: codex.ID, open.ID: claude.ID} {
					r, err := a.SendRequest(SendRequest{ChatID: m.ChatID, ReplyTo: id, Body: "own reply", AuthorKind: AuthorAgent, Seat: seat})
					if err != nil || r.ChatID == m.ChatID {
						t.Errorf("reply %+v %v", r, err)
					}
				}
				if _, err := a.ArchiveChat(""); err != nil {
					t.Error(err)
				}
			}
			n := a
			if end == "restart" {
				owner, now := seatOwner(codex.ID), time.Now()
				if ok, err := a.leases.take(m.ID, codex.ID, owner, ViaSeat, "", now.Add(time.Hour), now); !ok || err != nil {
					t.Fatal(ok, err)
				}
				if _, err := a.leases.start(owner, "", "", []string{m.ID}, now); err != nil {
					t.Fatal(err)
				}
				clearAndReply()
				a.stop()
				n = newProjectNodeAt(t, "morgott", p, data, listen(t), nil)
			} else {
				var fail error
				if end == "failure" {
					fail = errors.New("boom")
				}
				l.set(fail, func(spec LaunchSpec) {
					clearAndReply()
					if fail == nil {
						spec.Answer("final text")
					}
				})
				seatPass(t, a, l, time.Now())
			}
			if got := pendingIDs(seatByLabel(t, n, "Codex")); !slices.Equal(got, []string{open.ID}) {
				t.Fatalf("pending %v, want %s", got, open.ID)
			}
			if v, _ := n.leases.get(leaseKey(codex.ID, m.ID)); v.State != LeaseAcked {
				t.Fatalf("lease %+v", v)
			}
			var got []string
			for _, s := range n.chats.all() {
				for _, r := range s.msgs {
					if r.Message.ReplyTo == m.ID {
						got = append(got, r.Message.Body)
					}
				}
			}
			if !slices.Equal(got, []string{"own reply"}) {
				t.Fatalf("replies %q", got)
			}
		})
	}
}
