package node

import (
	"testing"
	"time"
)

// The answer to a send names the agents that get the message, or says that none does.
func TestSendResultNamesReceivers(t *testing.T) {
	dir := t.TempDir()
	a := seatNode(t, t.TempDir(), dir, &seatLauncher{})
	one := joinLive(t, a, ProviderClaude, "s-1", dir)
	chat, _ := a.NewProjectChat(nil)
	send := func(r SendRequest) SendResult {
		t.Helper()
		r.ChatID, r.Body, r.AuthorKind = chat.ID, "hi", AuthorAgent
		m, err := a.SendRequest(r)
		if err != nil {
			t.Fatal(err)
		}
		return a.sendResult(m)
	}
	if got := send(SendRequest{SessionID: "s-1"}); got.Note != "" || len(got.SeatDelivery) != 0 {
		t.Fatalf("alone in the chat: %+v", got)
	}
	joinLive(t, a, ProviderCodex, "t-1", dir)
	if got := send(SendRequest{SessionID: "s-1"}); got.Note != noteNobody || len(got.SeatDelivery) != 0 {
		t.Fatalf("names nobody: %+v", got)
	}
	q := send(SendRequest{SessionID: "s-1", AskSeats: []string{"all"}})
	if q.Note != "" || len(q.SeatDelivery) != 1 || q.SeatDelivery[0].Label != "Codex" || q.SeatDelivery[0].State != SeatDeliveryQueued {
		t.Fatalf("asks all: %+v", q)
	}
	reply := send(SendRequest{SessionID: "t-1", ReplyTo: q.ID})
	if reply.Note != "" || len(reply.SeatDelivery) != 1 || reply.SeatDelivery[0].Seat != one.ID {
		t.Fatalf("a reply informs its asker: %+v", reply)
	}
	deep := reply.Message
	deep.AutoDepth = MaxAutoDepth + 1
	if got := a.sendResult(deep); len(got.SeatDelivery) != 1 || got.SeatDelivery[0].Reason == HoldText(HoldAutoLimit) {
		t.Fatalf("the hop limit holds only what asks: %+v", got.SeatDelivery)
	}
	now := time.Now()
	if ok, err := a.leases.take(reply.ID, one.ID, "s-1", "hook", "tok", now.Add(time.Minute), now); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if _, err := a.Ack("", AckRequest{IDs: []string{reply.ID}, SessionID: "s-1"}); err != nil {
		t.Fatal(err)
	}
	if got := a.sendResult(reply.Message); len(got.SeatDelivery) != 1 || got.SeatDelivery[0].Label != one.Label || got.SeatDelivery[0].State != SeatDeliveryDelivered {
		t.Fatalf("read before the answer to the send: %+v", got.SeatDelivery)
	}
}
