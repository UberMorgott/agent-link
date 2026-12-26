package node

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// askSeat asks seat in chat as an agent.
func askSeat(t *testing.T, a *testNode, chat, seat, body string) Message {
	t.Helper()
	m, err := a.SendRequest(SendRequest{ChatID: chat, Body: body, AuthorKind: AuthorAgent, AskSeats: []string{seat}})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// newChat starts another chat (NewProjectChat returns the one there is).
func newChat(t *testing.T, a *testNode) string {
	t.Helper()
	a.ensureMu.Lock()
	defer a.ensureMu.Unlock()
	c, err := a.startProjectChatLocked([]string{a.cfg.Node}, "")
	if err != nil {
		t.Fatal(err)
	}
	return c.ID
}

// The observer of a wake for a seat's message (its lease has the seat's key)
// lasts until the thread, whose hooks are silent, gets to the prompt, also
// after a restart; a stale one is still expected behind a running turn.
func TestSeatQueueWakeDelayedMarker(t *testing.T) {
	t.Parallel()
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%v", restart), func(t *testing.T) {
			t.Parallel()
			l := &seatLauncher{}
			dir, home := t.TempDir(), t.TempDir()
			w := &fakeWaker{ready: true}
			a := newProjectNodeAt(t, "morgott", newTestProject(t), t.TempDir(), listen(t), nil)
			a.SetFolders(dir, nil)
			a.SetLauncher(l, ProviderClaude)
			a.SetSessionWaker(w)
			a.wakeEvery = time.Hour
			a.seatBusy = l.busy
			a.start(t)
			_, codex := addSeats(t, a)
			sid := codex.SessionID
			if _, err := a.RegisterSession(SessionRequest{SessionID: sid, Provider: ProviderCodex, Folder: dir, Wake: WakeQueue,
				Idle: true, CodexHome: home, TTLSec: staleQueueTTL}); err != nil {
				t.Fatal(err)
			}
			a.syncQueueWake()
			rollouts := filepath.Join(home, "sessions", "2026", "10", "13")
			if err := os.MkdirAll(rollouts, 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(rollouts, "rollout-x-"+sid+".jsonl")
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			m := askSeat(t, a, newChat(t, a), codex.ID, "review this seat")
			key := leaseKey(codex.ID, m.ID)
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			a.wakeIdle(ctx)
			lease, _ := a.leases.get(key)
			if w.count() != 1 || lease.State != LeaseLeased || !pointerToken(lease.Token) {
				t.Fatalf("wake %d %+v", w.count(), lease)
			}
			observed := func() bool { _, on := a.observed.Load(sid + "\x00" + lease.Token); return on }
			eventually(t, "the wake is observed", observed)
			if restart {
				stop()
				eventually(t, "the observer stopped", func() bool { return !observed() })
				a.resumeQueueObservers(t.Context())
				eventually(t, "the wake is observed again", observed)
			}
			time.Sleep(wakePoll + wakePoll/2) // the prompt waits past the observer's first look
			if !observed() {
				t.Fatal("the observer left the wake that is still queued")
			}
			if err := os.WriteFile(path, []byte(WakeMarker(lease.Token)+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			eventually(t, "the late prompt is proven shown", func() bool {
				got, _ := a.leases.get(key)
				return !got.Shown.IsZero()
			})
		})
	}
}

// A seat's lease is found by its owner and token, not by the message id.
func TestSeatLeaseMatchedByOwner(t *testing.T) {
	q := newStaleQueue(t)
	now := time.Now()
	if ok, err := q.a.leases.take("m1", "seat-1", "s-q", ViaQueue, "tok1", now, now); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if !q.a.queueLeaseActive("s-q", "tok1") || q.a.queueLeaseActive("s-q", "tok2") || q.a.queueLeaseActive("other", "tok1") {
		t.Fatal("the seat's open lease is not matched by owner and token")
	}
	if err := q.a.leases.fail("s-q", []string{"m1"}, "queued_stale", now); err != nil {
		t.Fatal(err)
	}
	q.rollout(turnLine("task_started", now))
	if s := q.session(); !q.a.queueLateStart(s, "tok1", now) || q.a.queueLateStart(s, "tok2", now) {
		t.Fatal("the seat's stale lease is not matched by owner and token")
	}
	if got := q.a.unfailed("s-q", []string{"m1", "m2"}); !slices.Equal(got, []string{"m2"}) {
		t.Fatalf("unfailed %v", got)
	}
}
