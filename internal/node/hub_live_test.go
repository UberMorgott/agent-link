package node

import (
	"net"
	"testing"
	"time"
)

// The lease sweep judges a session by every context of the Hub: the waiter's
// wake of one registered in another context alone keeps its lease and token
// and is neither listed nor granted again; once the session is live nowhere
// the wake is released.
func TestLeaseSweepOwnerLiveInOtherContext(t *testing.T) {
	h, p, dir := startHub(t), newTestProject(t), t.TempDir()
	b := newProjectNode(t, "b", p, listen(t), nil)
	b.start(t)
	home := onHub(t, h, newProjectNode(t, "a", newTestProject(t), h.ln, nil))
	a := newProjectNode(t, "a", p, h.ln, map[string]net.Listener{"b": b.peerLn})
	a.SetFolders(dir, nil)
	a.wakeEvery = time.Hour // the test sweeps
	onHub(t, h, a)
	eventually(t, "a<->b connected", func() bool { return a.Connected("b") && b.Connected("a") })
	home.SetFolders(dir, nil)
	if _, err := home.RegisterSession(SessionRequest{SessionID: "s-1", Provider: ProviderClaude, Folder: dir, Idle: true}); err != nil {
		t.Fatal(err)
	}
	q, err := a.SendRequest(SendRequest{To: "b", Body: "question", AuthorKind: AuthorAgent, SessionID: "s-1"})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "b has the question", func() bool { return b.OwnsMessage(q.ID) })
	m, err := b.SendRequest(SendRequest{ReplyTo: q.ID, Body: "answer", AuthorKind: AuthorAgent})
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "a has the answer", func() bool { return a.OwnsMessage(m.ID) })
	if got, err := a.Claim(ClaimRequest{IDs: []string{m.ID}, SessionID: "s-1", WakeToken: "tok12345"}); err != nil || len(got) != 1 {
		t.Fatalf("waiter's claim: %v %v", got, err)
	}

	a.leaseSweep(time.Now())
	if v := leaseViewOf(t, a, m.ID); v.State != LeaseLeased || v.Owner != "s-1" {
		t.Fatalf("swept while the session lives in another context: %+v", v)
	}
	if page, err := a.UnreadFor(dir, "s-1", "", 10); err != nil || page.Total != 0 || len(page.Woken) != 1 || page.Woken[0].WakeToken != "tok12345" {
		t.Fatalf("unread while the wake holds: %+v %v", page, err)
	}
	if got, err := a.Claim(ClaimRequest{IDs: []string{m.ID}, SessionID: "s-1"}); err != nil || len(got) != 0 {
		t.Fatalf("a hook without proof got it again: %v %v", got, err)
	}

	h.SetLoading(true)
	if err := home.EndSession("s-1"); err != nil {
		t.Fatal(err)
	}
	a.leaseSweep(time.Now()) // a context may still be starting: nobody can tell yet
	if v := leaseViewOf(t, a, m.ID); v.State != LeaseLeased {
		t.Fatalf("swept while the contexts start: %+v", v)
	}
	h.SetLoading(false)
	a.leaseSweep(time.Now())
	if v := leaseViewOf(t, a, m.ID); v.State != LeaseRetry || v.Reason != "session_gone" {
		t.Fatalf("the session is live nowhere: %+v", v)
	}
	if page, err := a.UnreadFor(dir, "s-1", "", 10); err != nil || page.Total != 1 || len(page.Woken) != 0 {
		t.Fatalf("unread after the release: %+v %v", page, err)
	}
}
