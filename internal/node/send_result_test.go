package node

import "testing"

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
	if got := send(SendRequest{SessionID: "t-1", ReplyTo: q.ID}); got.Note != "" || len(got.SeatDelivery) != 1 || got.SeatDelivery[0].Seat != one.ID {
		t.Fatalf("a reply informs its asker: %+v", got)
	}
}
