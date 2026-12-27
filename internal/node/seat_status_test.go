package node

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/UberMorgott/agent-link/internal/humantime"
)

// deepAsk asks seat to in the automatic chain root, past the hop limit.
func deepAsk(t *testing.T, a *testNode, chat, root string, from, to SeatView) Message {
	t.Helper()
	m, err := a.SendMessage(Message{ChatID: chat, Body: "one more round", AskSeats: []string{to.ID}, AuthorKind: AuthorAgent,
		Agent: &AgentRef{Seat: from.ID, Label: from.Label, Provider: from.Provider}, RootID: root, AutoDepth: MaxAutoDepth + 1})
	if err == nil {
		err = a.deliverToSeats(m, from.ID)
	}
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func releasedOf(s SeatView) []string {
	var out []string
	for _, p := range s.Pending {
		if p.Released {
			out = append(out, p.ID)
		}
	}
	return out
}

// A person's reply lets the paused asks of its chain run, on the seats it goes
// to alone; the automatic start of a seat releases nothing, the owner's Start
// everything of that seat. The release outlives a restart.
func TestPausedAskReleasedByPerson(t *testing.T) {
	l := &seatLauncher{}
	data := t.TempDir()
	a := seatNode(t, data, t.TempDir(), l)
	claude, codex := addSeats(t, a)
	chat, _ := a.NewProjectChat(nil)
	ask := func(body string) Message {
		t.Helper()
		m, err := a.SendRequest(SendRequest{ChatID: chat.ID, Body: body, AuthorKind: AuthorHuman})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	r1, r2 := ask("first topic"), ask("second topic")
	one := deepAsk(t, a, chat.ID, r1.ID, claude, codex)
	two := deepAsk(t, a, chat.ID, r2.ID, claude, codex)
	other := deepAsk(t, a, chat.ID, r1.ID, codex, claude)
	if s := seatByLabel(t, a, "Codex"); s.Status != SeatPaused {
		t.Fatalf("status %q", s.Status)
	}
	// The parent is in chain r1; the reply itself is the root of a new one.
	h, err := a.SendRequest(SendRequest{ChatID: chat.ID, Body: "go on", AuthorKind: AuthorHuman, ReplyTo: r1.ID, AskSeats: []string{codex.ID}})
	if err != nil {
		t.Fatal(err)
	}
	s := seatByLabel(t, a, "Codex")
	if got := releasedOf(s); !slices.Equal(got, []string{one.ID}) || !slices.Equal(pendingIDs(s), []string{one.ID, two.ID, h.ID}) {
		t.Fatalf("released %v of %+v", got, s.Pending)
	}
	if got := releasedOf(seatByLabel(t, a, "Claude")); len(got) != 0 {
		t.Fatalf("a seat the person did not address: %v (%s)", got, other.ID)
	}
	// A non-asking delivery to Claude in chain r1 (informed only, not in AskSeats) releases nothing.
	fyi, err := a.SendMessage(Message{ChatID: chat.ID, Body: "noted", AuthorKind: AuthorHuman, ReplyTo: one.ID})
	if err == nil {
		err = a.deliverToSeats(fyi, "")
	}
	if err != nil {
		t.Fatal(err)
	}
	if got := releasedOf(seatByLabel(t, a, "Claude")); len(got) != 0 {
		t.Fatalf("a non-asking delivery released %v", got)
	}
	st, err := openSeats(filepath.Dir(a.seats.path))
	if err != nil {
		t.Fatal(err)
	}
	if got := st.getLocked(codex.ID); !got.Pending[0].Released || got.Pending[1].Released {
		t.Fatalf("on disk %+v", got.Pending)
	}
	var prompts []string
	l.set(nil, nil)
	before := len(l.all())
	eventually(t, "released and human asks are handled", func() bool {
		a.seatsDue(context.Background(), time.Now())
		s := seatByLabel(t, a, "Codex")
		return s.Status == SeatPaused && slices.Equal(pendingIDs(s), []string{two.ID})
	})
	for _, r := range l.all()[before:] {
		if r.Seat == codex.ID {
			prompts = append(prompts, r.Prompt)
		}
	}
	all := strings.Join(prompts, "\n")
	if !strings.Contains(all, one.ID) || !strings.Contains(all, h.ID) || strings.Contains(all, two.ID) {
		t.Fatalf("turns ran for %q", all)
	}
	// The other chain stays paused, also when agent-link starts the seat itself.
	if _, err := a.StartSeat(codex.ID, false); err != nil {
		t.Fatal(err)
	}
	if s := seatByLabel(t, a, "Codex"); s.Status != SeatPaused || !slices.Equal(pendingIDs(s), []string{two.ID}) {
		t.Fatalf("after the automatic start %q %+v", s.Status, s.Pending)
	}
	if _, err := a.ResumeSeat(codex.ID, false); err != nil {
		t.Fatal(err)
	}
	if got := releasedOf(seatByLabel(t, a, "Codex")); !slices.Equal(got, []string{two.ID}) {
		t.Fatalf("the owner's Start released %v", got)
	}
	a.seatsDue(context.Background(), time.Now())
	eventually(t, "the released ask is handled", func() bool { return len(seatByLabel(t, a, "Codex").Pending) == 0 })
}

// A session that read a paused ask keeps it: it is no answer. It hears of it
// once, and gets it as an ask when a person releases it.
func TestPausedAskSurvivesHookAck(t *testing.T) {
	dir := t.TempDir()
	a := seatNode(t, t.TempDir(), dir, &seatLauncher{})
	one := joinLive(t, a, ProviderClaude, "s-1", dir)
	two := joinLive(t, a, ProviderCodex, "t-1", dir)
	chat, _ := a.NewProjectChat(nil)
	q := deepAsk(t, a, chat.ID, newID(), one, two)
	list := func() []UnreadMessage {
		t.Helper()
		p, err := a.UnreadFor(dir, "t-1", "", 10)
		if err != nil {
			t.Fatal(err)
		}
		return p.Messages
	}
	got := list()
	if len(got) != 1 || !got[0].Paused || !strings.Contains(FormatUnread(got[0]), "paused by the auto-hop limit (8): waits for a person, do not reply") {
		t.Fatalf("listed %+v", got)
	}
	if granted, err := a.Deliver("t-1", []string{q.ID}, []string{q.ID}); err != nil || len(granted) != 1 {
		t.Fatal(granted, err)
	}
	if d := seatDeliveries(t, a, chat.ID, q.ID)["Codex"]; d.State != SeatDeliveryQueued || !d.Paused || d.Reason != HoldText(HoldAutoLimit)+" (8)" {
		t.Fatalf("delivery %+v", d)
	}
	if got := list(); len(got) != 0 {
		t.Fatalf("listed again %+v", got)
	}
	if _, err := a.ResumeSeat(two.ID, false); err != nil {
		t.Fatal(err)
	}
	if got := list(); len(got) != 1 || !got[0].AsksYou {
		t.Fatalf("released %+v", got)
	}
	if granted, err := a.Deliver("t-1", []string{q.ID}, nil); err != nil || len(granted) != 1 {
		t.Fatal(granted, err)
	}
	if d := seatDeliveries(t, a, chat.ID, q.ID)["Codex"]; d.State != SeatDeliveryDelivered {
		t.Fatalf("delivery %+v", d)
	}
}

// The reasons a message waits tell the seat's own request from another one,
// say when a failed seat tries again (a turn without a reply is a failed try
// too), that a person must start it, and the project's own hop limit.
func TestSeatDeliveryReasons(t *testing.T) {
	a := seatNode(t, t.TempDir(), t.TempDir(), &seatLauncher{})
	claude, codex := addSeats(t, a)
	chat, _ := a.NewProjectChat(nil)
	m := askSeat(t, a, chat.ID, codex.ID, "work")
	set := func(f func(*Seat)) {
		a.seats.mu.Lock()
		defer a.seats.mu.Unlock()
		f(a.seats.getLocked(codex.ID))
	}
	check := func(state, person, agent string) {
		t.Helper()
		d := seatDeliveries(t, a, chat.ID, m.ID)["Codex"]
		if got := agentReason(d.Reason); d.State != state || d.Reason != person || got != agent {
			t.Fatalf("got %q %q %q, want %q %q", d.State, d.Reason, got, person, agent)
		}
	}
	check(SeatDeliveryQueued, whyStarting, "standby: waits for the agent to start")
	set(func(*Seat) { a.seats.run[codex.ID] = func() {} })
	check(SeatDeliveryQueued, whyOther, "agent is busy with another message")
	now := time.Now()
	if ok, err := a.leases.take(m.ID, codex.ID, seatOwner(codex.ID), ViaSeat, "", now.Add(time.Hour), now); !ok || err != nil {
		t.Fatal(ok, err)
	}
	check(SeatDeliveryQueued, whyRunning, "agent is working on this message")
	set(func(*Seat) { delete(a.seats.run, codex.ID) })
	if err := a.leases.forget(leaseKey(codex.ID, m.ID)); err != nil {
		t.Fatal(err)
	}
	at := now.Add(5 * time.Minute)
	set(func(s *Seat) { s.RetryAt = at })
	check(SeatDeliveryQueued, whyRetry+" "+humantime.Format(at), "last try gave no reply, next try "+humantime.Format(at))
	set(func(s *Seat) { s.Fails = len(seatRetry) + 1; s.RetryAt = time.Time{}; a.seats.errs[codex.ID] = "boom" })
	check(SeatDeliveryFailed, whyHuman+": boom", "needs human: retries exhausted, owner must press Start: boom")
	if st := a.SeatAsk(codex.ID, m.ID, now.Add(time.Hour)); !st.Stuck || !st.RetryAt.IsZero() || st.Error != "boom" {
		t.Fatalf("needs_human SeatAsk %+v", st)
	}
	set(func(s *Seat) { s.Fails = 1; s.RetryAt = at; a.seats.errs[codex.ID] = "You've hit your usage limit" })
	if st := a.SeatAsk(codex.ID, m.ID, now.Add(time.Hour)); !st.Stuck || !st.RetryAt.Equal(at) {
		t.Fatalf("retry_at SeatAsk %+v", st)
	}
	// The limit in the text is the project's; a stopped node is a plain pause.
	set(func(s *Seat) { s.Fails, s.RetryAt = 0, time.Time{} })
	a.SetAutonomy(Autonomy{MaxDepth: 3})
	m = deepAsk(t, a, chat.ID, newID(), claude, codex)
	check(SeatDeliveryQueued, HoldText(HoldAutoLimit)+" (3)", "paused, needs a person: auto-hop limit reached (3)")
	m.HoldReason = HoldAutoLimit
	if res := a.SendResult(m); res.Note != "paused, needs a person: auto-hop limit reached (3)" {
		t.Fatalf("note %q", res.Note)
	}
	a.SetStopped(true)
	check(SeatDeliveryQueued, whyPaused, "agents paused by owner")
}

// whyRetry holds truthfully after both a failed launch and a turn that ran but
// gave no reply.
func TestWhyRetryCoversStartFailAndNoReply(t *testing.T) {
	l := &seatLauncher{}
	a := seatNode(t, t.TempDir(), t.TempDir(), l)
	_, codex := addSeats(t, a)
	chat, _ := a.NewProjectChat(nil)
	check := func(id string) {
		t.Helper()
		eventually(t, "retry scheduled", func() bool {
			s := seatByLabel(t, a, "Codex")
			return s.Status != SeatRunning && !s.RetryAt.IsZero()
		})
		at := seatByLabel(t, a, "Codex").RetryAt
		d := seatDeliveries(t, a, chat.ID, id)["Codex"]
		wantRu := whyRetry + " " + humantime.Format(at)
		wantEn := "last try gave no reply, next try " + humantime.Format(at)
		if d.State != SeatDeliveryQueued || d.Reason != wantRu || agentReason(d.Reason) != wantEn {
			t.Fatalf("got %+v (%q), want %q / %q", d, agentReason(d.Reason), wantRu, wantEn)
		}
	}
	l.set(errors.New("exec failed"), nil)
	m1 := askSeat(t, a, chat.ID, codex.ID, "start fail")
	a.seatsDue(context.Background(), time.Now())
	check(m1.ID)

	// Reset and verify a turn that succeeds without answering the ask.
	a.seatAck("", codex.ID, []string{m1.ID}, nil)
	if _, err := a.StartSeat(codex.ID, false); err != nil {
		t.Fatal(err)
	}
	l.set(nil, func(spec LaunchSpec) { spec.Answer("") })
	m2 := askSeat(t, a, chat.ID, codex.ID, "no reply")
	a.seatsDue(context.Background(), time.Now())
	check(m2.ID)
}

// A joined Codex whose wake failed is idle, not waiting for its person.
func TestFailedWakeIsSaid(t *testing.T) {
	dir := t.TempDir()
	w := &fakeWaker{ready: true, err: errors.New("no daemon")}
	a := newProjectNodeAt(t, "morgott", newTestProject(t), t.TempDir(), listen(t), nil)
	a.SetFolders(dir, nil)
	a.SetSessionWaker(w)
	a.wakeEvery = time.Hour
	a.start(t)
	s, err := a.JoinSeat(ProviderCodex, "t-1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.RegisterSession(SessionRequest{SessionID: "t-1", Provider: ProviderCodex, Folder: dir, Wake: WakeQueue, Idle: true, CodexHome: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	a.syncQueueWake()
	chat, _ := a.NewProjectChat(nil)
	m := askSeat(t, a, chat.ID, s.ID, "hi")
	reason := func() string { return seatDeliveries(t, a, chat.ID, m.ID)["Codex"].Reason }
	if got := reason(); got != nudgeWaits {
		t.Fatalf("before the wake %q", got)
	}
	a.wakeIdle(t.Context())
	if got := reason(); w.count() != 1 || got != whyWake {
		t.Fatalf("after %d wakes %q", w.count(), got)
	}
}

// A session last seen before this boot is out of contact until its next event,
// whatever is left of its TTL; its messages wait. One seen since is not.
func TestSessionFromBeforeBootIsOutOfContact(t *testing.T) {
	dir, data, p := t.TempDir(), t.TempDir(), newTestProject(t)
	now := time.Now().UTC()
	session := func(id string, seen time.Time) Session {
		return Session{SessionID: id, Provider: ProviderCodex, Folder: dir, Wake: WakeQueue, Asked: WakeQueue, Idle: true,
			TTLSec: int(MaxSessionTTL / time.Second), RegisteredAt: seen, LastSeen: seen, LastActive: seen}
	}
	was := bootTime
	t.Cleanup(func() { bootTime = was })
	bootTime = func() time.Time { return now.Add(-time.Hour) }
	if err := writeJSON(filepath.Join(data, "sessions.json"), []Session{session("old", now.Add(-2*time.Hour)), session("new", now.Add(-30*time.Minute)),
		session("skew", now.Add(-time.Hour-bootSlack/2))}); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(filepath.Join(data, "seats.json"), []Seat{{ID: "seat-1", Provider: ProviderCodex, Label: "Codex", SessionID: "old", Joined: true}}); err != nil {
		t.Fatal(err)
	}
	a := seatNodeOf(t, p, data, dir, &seatLauncher{})
	for id, want := range map[string]bool{"old": false, "new": true, "skew": true} {
		if _, live := a.SessionLive(id); live != want {
			t.Fatalf("%s live %v", id, live)
		}
	}
	// A backward clock jump must never revive a pre-boot cleared session (TTLSec == 0).
	a.sess.mu.Lock()
	oldCleared := *a.sess.sessions["old"]
	a.sess.mu.Unlock()
	if oldCleared.TTLSec != 0 || oldCleared.live(oldCleared.LastSeen.Add(-time.Hour)) {
		t.Fatalf("pre-boot session live under backward clock jump: %+v", oldCleared)
	}
	chat, _ := a.NewProjectChat(nil)
	m := askSeat(t, a, chat.ID, "seat-1", "hi")
	if d := seatDeliveries(t, a, chat.ID, m.ID)["Codex"]; d.State != SeatDeliveryQueued || d.Reason != whyOffline {
		t.Fatalf("delivery %+v", d)
	}
	if _, err := a.RegisterSession(SessionRequest{SessionID: "old", Provider: ProviderCodex, Folder: dir, Wake: WakeQueue, Idle: true}); err != nil {
		t.Fatal(err)
	}
	if s := seatByLabel(t, a, "Codex"); s.Status != SeatIdle || len(s.Pending) != 1 {
		t.Fatalf("back %+v", s)
	}
	// Nothing known of the boot (another OS): the TTL alone counts.
	bootTime = func() time.Time { return time.Time{} }
	r, err := openSessions(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range r.sessions {
		if !s.live(time.Now()) {
			t.Fatalf("out of contact without a boot time: %+v", s)
		}
	}
}

// A paused-copy ACK must never consume a released ask, under both interleavings:
// (a) claim -> release -> ack(paused), and (b) list -> release -> claim -> ack(paused).
func TestPausedCopyAckNeverConsumesReleasedAsk(t *testing.T) {
	for _, tc := range []struct {
		name       string
		claimFirst bool
	}{
		{name: "claim_release_ack", claimFirst: true},
		{name: "list_release_claim_ack", claimFirst: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, dir, p := t.TempDir(), t.TempDir(), newTestProject(t)
			a := seatNodeOf(t, p, data, dir, &seatLauncher{})
			one := joinLive(t, a, ProviderClaude, "s-1", dir)
			two := joinLive(t, a, ProviderCodex, "t-1", dir)
			chat, _ := a.NewProjectChat(nil)
			q := deepAsk(t, a, chat.ID, newID(), one, two)

			listed, err := a.UnreadFor(dir, "t-1", "", 10)
			if err != nil || len(listed.Messages) != 1 || !listed.Messages[0].Paused || listed.Messages[0].AsksYou {
				t.Fatalf("initial unread: %+v %v", listed.Messages, err)
			}
			claim := func() {
				t.Helper()
				if got, err := a.Claim(ClaimRequest{IDs: []string{q.ID}, SessionID: "t-1"}); err != nil || !slices.Equal(got, []string{q.ID}) {
					t.Fatalf("claim: %v %v", got, err)
				}
			}
			release := func() {
				t.Helper()
				if _, err := a.ResumeSeat(two.ID, false); err != nil {
					t.Fatal(err)
				}
			}
			if tc.claimFirst {
				claim()
				release()
			} else {
				release()
				claim()
			}
			if _, err := a.Ack("", AckRequest{IDs: []string{q.ID}, Paused: []string{q.ID}, SessionID: "t-1"}); err != nil {
				t.Fatal(err)
			}
			if d := seatDeliveries(t, a, chat.ID, q.ID)["Codex"]; d.State != SeatDeliveryQueued {
				t.Fatalf("paused ack consumed released ask: %+v", d)
			}
			a.stop()

			// Reload node: the released ask must appear once as actionable.
			b := seatNodeOf(t, p, data, dir, &seatLauncher{})
			if _, err := b.RegisterSession(SessionRequest{SessionID: "t-1", Provider: ProviderCodex, Folder: dir, Wake: WakeQueue, Idle: true}); err != nil {
				t.Fatal(err)
			}
			after, err := b.UnreadFor(dir, "t-1", "", 10)
			if err != nil || len(after.Messages) != 1 || after.Messages[0].ID != q.ID || !after.Messages[0].AsksYou || after.Messages[0].Paused {
				t.Fatalf("after reload: %+v %v", after.Messages, err)
			}
			if _, err := b.Ack("", AckRequest{IDs: []string{q.ID}, SessionID: "t-1"}); err != nil {
				t.Fatal(err)
			}
			if d := seatDeliveries(t, b, chat.ID, q.ID)["Codex"]; d.State != SeatDeliveryDelivered {
				t.Fatalf("normal ack delivery: %+v", d)
			}
			empty, err := b.UnreadFor(dir, "t-1", "", 10)
			if err != nil || len(empty.Messages) != 0 {
				t.Fatalf("still unread after normal ack: %+v %v", empty.Messages, err)
			}
		})
	}
}

// Pointer fetch lists a paused ask, a person releases it before Deliver runs,
// and Deliver carries the paused id: after reload, the released ask gets one
// actionable delivery.
func TestPointerDeliverPausedReleasePreservesAsk(t *testing.T) {
	data, dir, p := t.TempDir(), t.TempDir(), newTestProject(t)
	a := seatNodeOf(t, p, data, dir, &seatLauncher{})
	one := joinLive(t, a, ProviderClaude, "s-1", dir)
	two := joinLive(t, a, ProviderCodex, "t-1", dir)
	chat, _ := a.NewProjectChat(nil)
	q := deepAsk(t, a, chat.ID, newID(), one, two)

	listed, err := a.UnreadFor(dir, "t-1", "", 10)
	if err != nil || len(listed.Messages) != 1 || !listed.Messages[0].Paused {
		t.Fatalf("initial unread: %+v %v", listed.Messages, err)
	}
	if _, err := a.ResumeSeat(two.ID, false); err != nil {
		t.Fatal(err)
	}
	if granted, err := a.Deliver("t-1", []string{q.ID}, pausedIDs(listed.Messages)); err != nil || !slices.Equal(granted, []string{q.ID}) {
		t.Fatalf("deliver: %v %v", granted, err)
	}
	a.stop()

	b := seatNodeOf(t, p, data, dir, &seatLauncher{})
	if _, err := b.RegisterSession(SessionRequest{SessionID: "t-1", Provider: ProviderCodex, Folder: dir, Wake: WakeQueue, Idle: true}); err != nil {
		t.Fatal(err)
	}
	after, err := b.UnreadFor(dir, "t-1", "", 10)
	if err != nil || len(after.Messages) != 1 || after.Messages[0].ID != q.ID || !after.Messages[0].AsksYou || after.Messages[0].Paused {
		t.Fatalf("after reload: %+v %v", after.Messages, err)
	}
	if granted, err := b.Deliver("t-1", []string{q.ID}, pausedIDs(after.Messages)); err != nil || !slices.Equal(granted, []string{q.ID}) {
		t.Fatalf("normal deliver: %v %v", granted, err)
	}
	if d := seatDeliveries(t, b, chat.ID, q.ID)["Codex"]; d.State != SeatDeliveryDelivered {
		t.Fatalf("delivery: %+v", d)
	}
	if empty, err := b.UnreadFor(dir, "t-1", "", 10); err != nil || len(empty.Messages) != 0 {
		t.Fatalf("unread after normal deliver: %+v %v", empty.Messages, err)
	}
}

// Persisted logon identity determines liveness without clock math for new
// records, while legacy records without logon_id keep the bootTime fallback.
func TestSessionLogonIDReload(t *testing.T) {
	dir, data, p := t.TempDir(), t.TempDir(), newTestProject(t)
	wasLogon, wasBoot := currentLogonID, bootTime
	t.Cleanup(func() { currentLogonID, bootTime = wasLogon, wasBoot })

	now := time.Now().UTC()
	currentLogonID = func() string { return "wts:1:1000" }
	// Simulate a +5m wall-clock jump (bootTime appears after LastSeen): must not kill a logon_id record.
	bootTime = func() time.Time { return now.Add(5 * time.Minute) }

	a := seatNodeOf(t, p, data, dir, &seatLauncher{})
	reg, err := a.RegisterSession(SessionRequest{SessionID: "s-logon", Provider: ProviderCodex, Folder: dir, Wake: WakeQueue, Idle: true, TTLSec: int(MaxSessionTTL / time.Second)})
	if err != nil || reg.LogonID != "wts:1:1000" {
		t.Fatalf("register: %+v %v", reg, err)
	}
	a.stop()

	// Same logon + +5m clock jump -> stays live.
	r, err := openSessions(data)
	if err != nil {
		t.Fatal(err)
	}
	if s := r.sessions["s-logon"]; s == nil || !s.live(now) || s.TTLSec == 0 {
		t.Fatalf("same logon with clock jump should stay live: %+v", s)
	}

	// API failure (currentLogonID == "") -> stays live.
	currentLogonID = func() string { return "" }
	r, err = openSessions(data)
	if err != nil {
		t.Fatal(err)
	}
	if s := r.sessions["s-logon"]; s == nil || !s.live(now) || s.TTLSec == 0 {
		t.Fatalf("API failure should keep session live: %+v", s)
	}

	// Different logon -> out of contact (TTLSec == 0) until next RegisterSession.
	currentLogonID = func() string { return "wts:2:2000" }
	b := seatNodeOf(t, p, data, dir, &seatLauncher{})
	if _, live := b.SessionLive("s-logon"); live {
		t.Fatal("different logon should be out of contact")
	}
	b.sess.mu.Lock()
	cleared := *b.sess.sessions["s-logon"]
	b.sess.mu.Unlock()
	if cleared.TTLSec != 0 {
		t.Fatalf("expected TTLSec=0 for different logon, got %+v", cleared)
	}
	reg2, err := b.RegisterSession(SessionRequest{SessionID: "s-logon", Provider: ProviderCodex, Folder: dir, Wake: WakeQueue, Idle: true})
	if err != nil || reg2.LogonID != "wts:2:2000" {
		t.Fatalf("re-register in new logon: %+v %v", reg2, err)
	}
	if _, live := b.SessionLive("s-logon"); !live {
		t.Fatal("re-registered session should be live")
	}
	b.stop()

	// Legacy record (LogonID == "") uses bootTime fallback.
	legacyDir := t.TempDir()
	bootTime = func() time.Time { return now.Add(-time.Hour) }
	currentLogonID = func() string { return "wts:2:2000" }
	legacy := []Session{
		{SessionID: "leg-old", Provider: ProviderCodex, Folder: dir, Wake: WakeQueue, TTLSec: int(MaxSessionTTL / time.Second), LastSeen: now.Add(-2 * time.Hour)},
		{SessionID: "leg-new", Provider: ProviderCodex, Folder: dir, Wake: WakeQueue, TTLSec: int(MaxSessionTTL / time.Second), LastSeen: now.Add(-10 * time.Minute)},
	}
	if err := writeJSON(filepath.Join(legacyDir, "sessions.json"), legacy); err != nil {
		t.Fatal(err)
	}
	r, err = openSessions(legacyDir)
	if err != nil {
		t.Fatal(err)
	}
	if r.sessions["leg-old"].TTLSec != 0 || r.sessions["leg-old"].live(now) {
		t.Fatalf("legacy pre-boot should be out of contact: %+v", r.sessions["leg-old"])
	}
	if !r.sessions["leg-new"].live(now) {
		t.Fatalf("legacy post-boot should stay live: %+v", r.sessions["leg-new"])
	}
}

func TestSystemLogonIDWindows(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("windows only")
	}
	id1 := systemLogonID()
	id2 := systemLogonID()
	t.Logf("systemLogonID() = %q", id1)
	if !strings.HasPrefix(id1, "wts:") || len(strings.Split(id1, ":")) != 3 {
		t.Fatalf("unexpected systemLogonID: %q", id1)
	}
	if id1 != id2 {
		t.Fatalf("unstable systemLogonID: %q != %q", id1, id2)
	}
}

// A delayed paused-copy ACK must never clear a newer actionable wake's mark or
// lease after the ask was released and the old paused claim expired.
func TestPausedAckDoesNotClearNewerWake(t *testing.T) {
	dir := t.TempDir()
	a := seatNode(t, t.TempDir(), dir, &seatLauncher{})
	one := joinLive(t, a, ProviderClaude, "s-1", dir)
	two := joinLive(t, a, ProviderCodex, "t-1", dir)
	chat, _ := a.NewProjectChat(nil)
	q := deepAsk(t, a, chat.ID, newID(), one, two)

	listed, err := a.UnreadFor(dir, "t-1", "", 10)
	if err != nil || len(listed.Messages) != 1 || !listed.Messages[0].Paused {
		t.Fatalf("initial unread: %+v %v", listed.Messages, err)
	}
	if got, err := a.Claim(ClaimRequest{IDs: []string{q.ID}, SessionID: "t-1"}); err != nil || !slices.Equal(got, []string{q.ID}) {
		t.Fatalf("paused claim: %v %v", got, err)
	}
	if _, err := a.ResumeSeat(two.ID, false); err != nil {
		t.Fatal(err)
	}

	// Expire the old paused hook claim so a newer actionable wake claims the ask.
	k := seatKey(two.ID, q.ID)
	a.seats.mu.Lock()
	m := a.seats.marks[k]
	m.at = time.Now().Add(-2 * claimTTL)
	a.seats.marks[k] = m
	a.seats.mu.Unlock()

	const wakeTok = "waketok01"
	if got, err := a.Claim(ClaimRequest{IDs: []string{q.ID}, SessionID: "t-1", WakeToken: wakeTok}); err != nil || !slices.Equal(got, []string{q.ID}) {
		t.Fatalf("wake claim: %v %v", got, err)
	}

	// Delayed stale paused ACK arrives after the newer wake took over.
	if _, err := a.Ack("", AckRequest{IDs: []string{q.ID}, Paused: []string{q.ID}, SessionID: "t-1"}); err != nil {
		t.Fatal(err)
	}
	l, ok := a.leases.get(leaseKey(two.ID, q.ID))
	if !ok || l.State != LeaseLeased || l.Owner != "t-1" || l.Via != ViaWaiter || l.Token != wakeTok {
		t.Fatalf("wake lease damaged by stale paused ack: ok=%v %+v", ok, l)
	}
	if tok, woke, turn := a.seats.held(two.ID, q.ID); !woke || turn || tok != wakeTok {
		t.Fatalf("wake mark damaged by stale paused ack: tok=%q woke=%v turn=%v", tok, woke, turn)
	}
	page, err := a.UnreadFor(dir, "t-1", "", 10)
	if err != nil || len(page.Messages) != 0 || len(page.Woken) != 1 || page.Woken[0].ID != q.ID || page.Woken[0].WakeToken != wakeTok {
		t.Fatalf("unread after stale paused ack: msgs=%+v woken=%+v err=%v", page.Messages, page.Woken, err)
	}

	// Real wake ACK (without Paused) consumes the ask cleanly.
	if _, err := a.Ack("", AckRequest{IDs: []string{q.ID}, SessionID: "t-1"}); err != nil {
		t.Fatal(err)
	}
	if d := seatDeliveries(t, a, chat.ID, q.ID)["Codex"]; d.State != SeatDeliveryDelivered {
		t.Fatalf("delivery after real wake ack: %+v", d)
	}
	if l, ok := a.leases.get(leaseKey(two.ID, q.ID)); !ok || l.State != LeaseAcked {
		t.Fatalf("lease after real wake ack: ok=%v %+v", ok, l)
	}
	if empty, err := a.UnreadFor(dir, "t-1", "", 10); err != nil || len(empty.Messages) != 0 || len(empty.Woken) != 0 {
		t.Fatalf("still unread after real wake ack: msgs=%+v woken=%+v err=%v", empty.Messages, empty.Woken, err)
	}
}

// Initial registration when currentLogonID fails persists logonUnknown so
// reopen does not fall back to legacy bootTime; a later valid registration
// backfills the real LogonID and logon changes expire it as usual.
func TestSessionLogonUnknownDoesNotFallbackToBoot(t *testing.T) {
	dir, data, p := t.TempDir(), t.TempDir(), newTestProject(t)
	wasLogon, wasBoot := currentLogonID, bootTime
	t.Cleanup(func() { currentLogonID, bootTime = wasLogon, wasBoot })

	now := time.Now().UTC()
	currentLogonID = func() string { return "" }
	bootTime = func() time.Time { return now.Add(5 * time.Minute) }

	a := seatNodeOf(t, p, data, dir, &seatLauncher{})
	reg, err := a.RegisterSession(SessionRequest{SessionID: "s-unknown", Provider: ProviderCodex, Folder: dir, Wake: WakeQueue, Idle: true, TTLSec: int(MaxSessionTTL / time.Second)})
	if err != nil || reg.LogonID != logonUnknown {
		t.Fatalf("register with empty logon: %+v %v", reg, err)
	}
	a.stop()

	// Reopen with clock +5m within TTL and bootTime after LastSeen: must stay live.
	r, err := openSessions(data)
	if err != nil {
		t.Fatal(err)
	}
	s := r.sessions["s-unknown"]
	if s == nil || s.LogonID != logonUnknown || s.TTLSec == 0 || !s.live(now.Add(5*time.Minute)) {
		t.Fatalf("unknown logon session expired by bootTime fallback: %+v", s)
	}

	// Re-register once WTS recovers: backfills real LogonID.
	currentLogonID = func() string { return "wts:1:1000" }
	b := seatNodeOf(t, p, data, dir, &seatLauncher{})
	if _, live := b.SessionLive("s-unknown"); !live {
		t.Fatal("unknown logon session should stay live on reopen")
	}
	reg2, err := b.RegisterSession(SessionRequest{SessionID: "s-unknown", Provider: ProviderCodex, Folder: dir, Wake: WakeQueue, Idle: true, TTLSec: int(MaxSessionTTL / time.Second)})
	if err != nil || reg2.LogonID != "wts:1:1000" {
		t.Fatalf("backfill logon: %+v %v", reg2, err)
	}
	b.stop()

	// Subsequent logon change expires the backfilled session.
	currentLogonID = func() string { return "wts:2:2000" }
	r, err = openSessions(data)
	if err != nil {
		t.Fatal(err)
	}
	s = r.sessions["s-unknown"]
	if s == nil || s.TTLSec != 0 || s.live(now.Add(5*time.Minute)) {
		t.Fatalf("backfilled session should expire on logon change: %+v", s)
	}
}
