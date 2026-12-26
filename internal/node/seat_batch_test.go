package node

import (
	"context"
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
