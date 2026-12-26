package node

import (
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func openRecord(t *testing.T, path string) *ThreadRecord {
	t.Helper()
	return OpenThreadRecord(path, slog.New(slog.DiscardHandler))
}

func recorded(t *testing.T, r *ThreadRecord) []string {
	t.Helper()
	ids, err := r.Threads()
	if err != nil {
		t.Fatal(err)
	}
	return slices.Sorted(maps.Keys(ids))
}

// The record holds the Codex threads the node opened for its seats, on disk
// and also for a seat already gone, which it dates; an archived one stays.
func TestThreadRecordFollowsSeats(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", "seat_threads.json")
	a := seatNode(t, t.TempDir(), t.TempDir(), &seatLauncher{})
	_, codex := addSeats(t, a)
	// Seats from before the record enter it when the node gets it.
	a.SetThreadRecord(openRecord(t, path))
	if got := recorded(t, openRecord(t, path)); !slices.Equal(got, []string{codex.SessionID}) {
		t.Fatalf("seeded %v, want %s", got, codex.SessionID)
	}
	a.bindSeat(codex.Seat, "second")
	if got := recorded(t, openRecord(t, path)); !slices.Equal(got, []string{codex.SessionID, "second"}) {
		t.Fatalf("recorded %v", got)
	}
	if err := a.RemoveSeat(codex.ID); err != nil {
		t.Fatal(err)
	}
	waitArchives(t, a)
	ids, err := openRecord(t, path).Threads()
	if e := ids["second"]; err != nil || !e.Archived || time.Since(e.Gone).Abs() > time.Minute || !ids[codex.SessionID].Gone.IsZero() {
		t.Fatalf("after the archive %+v (%v)", ids, err)
	}
	// No launcher archives: a thread of a seat already gone stays recorded.
	a.launcher = &fakeLauncher{}
	a.bindSeat(codex.Seat, "late")
	if got := recorded(t, openRecord(t, path)); !slices.Contains(got, "late") {
		t.Fatalf("a gone seat's thread is not recorded: %v", got)
	}
}

// A joined session is the person's own: it never enters the record, and a
// former seat's thread leaves it when its person joins with it.
func TestThreadRecordLeavesOutJoined(t *testing.T) {
	path := filepath.Join(t.TempDir(), "seat_threads.json")
	dir := t.TempDir()
	a := seatNode(t, t.TempDir(), dir, &seatLauncher{})
	r := openRecord(t, path)
	r.setSeated(time.Time{}, "adopted")
	a.SetThreadRecord(r)
	own := joinLive(t, a, ProviderCodex, "own", dir)
	joinLive(t, a, ProviderCodex, "adopted", dir)
	a.SetThreadRecord(r) // as at the next start
	a.bindSeat(own.Seat, "own")
	if err := a.RemoveSeat(own.ID); err != nil {
		t.Fatal(err)
	}
	if got := recorded(t, openRecord(t, path)); len(got) != 0 {
		t.Fatalf("recorded joined sessions %v", got)
	}
}

// A record that cannot be read is reported and never overwritten.
func TestThreadRecordUnreadable(t *testing.T) {
	path := t.TempDir() // a directory: not readable as a file
	r := openRecord(t, path)
	r.setSeated(time.Time{}, "x")
	if _, err := r.Threads(); err == nil {
		t.Fatal("an unreadable record was used")
	}
	if st, err := os.Stat(path); err != nil || !st.IsDir() {
		t.Fatalf("overwritten: %v", err)
	}
	path = filepath.Join(t.TempDir(), "locked.json") // unreadable at the start alone
	r = openRecord(t, path)
	r.err = os.ErrPermission
	r.setSeated(time.Time{}, "x")
	if _, err := os.Stat(path); err == nil {
		t.Fatal("written over")
	}
}

// A former seat's thread whose person joined with it before its archival ran is
// theirs: it is neither archived nor recorded, also after they leave.
func TestArchiveSparesJoined(t *testing.T) {
	dir, l := t.TempDir(), &seatLauncher{}
	a := seatNode(t, t.TempDir(), dir, l)
	r := openRecord(t, filepath.Join(t.TempDir(), "seat_threads.json"))
	r.setSeated(time.Time{}, "own")
	a.SetThreadRecord(r)
	own := joinLive(t, a, ProviderCodex, "own", dir)
	a.archiveSeatSessions([]Seat{{ID: "former", Provider: ProviderCodex, SessionID: "own"}})
	waitArchives(t, a)
	if err := a.RemoveSeat(own.ID); err != nil {
		t.Fatal(err)
	}
	waitArchives(t, a)
	if got := l.archivedAll(); len(got) != 0 || len(recorded(t, r)) != 0 {
		t.Fatalf("archived %v, recorded %v", got, recorded(t, r))
	}
}

// The list of ids of 0.6.88 is read whole: its turns count as from before the
// record, a time that stays with every later start, and no thread is dated gone.
func TestThreadRecordUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "seat_threads.json")
	if err := os.WriteFile(path, []byte(`["a","b"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	first, err := openRecord(t, path).Threads()
	if err != nil || len(first) != 2 || time.Since(first["a"].Before).Abs() > time.Minute || !first["a"].Gone.IsZero() {
		t.Fatalf("read %+v (%v)", first, err)
	}
	r := openRecord(t, path)
	r.addTurn("a", "t1")
	r.addTurn("a", "")
	then, err := openRecord(t, path).Threads()
	if err != nil || !then["a"].Before.Equal(first["a"].Before) || !then["b"].Before.Equal(first["b"].Before) || !slices.Equal(then["a"].Turns, []string{"t1"}) {
		t.Fatalf("read again %+v (%v), want %+v", then, err, first)
	}
	// The first note of a missing seat counts, until a seat has the thread again.
	day := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	r.SetGone(day, "a", "unknown")
	r.SetGone(day.Add(time.Hour), "a")
	if e, _ := openRecord(t, path).Threads(); !e["a"].Gone.Equal(day) || len(e) != 2 {
		t.Fatalf("gone %+v", e)
	}
	r.setSeated(time.Time{}, "a")
	if e, _ := r.Threads(); !e["a"].Gone.IsZero() || !e["a"].Before.Equal(first["a"].Before) {
		t.Fatalf("seated again %+v", e["a"])
	}
}

// ThreadUse sees everything that runs, waits or is held for a seat's thread; a
// seat whose thread was deleted stays idle until a message, which gets a new
// thread without an error.
func TestForgottenThreadStartsAnew(t *testing.T) {
	dir, l := t.TempDir(), &seatLauncher{}
	a := seatNode(t, t.TempDir(), dir, l)
	_, codex := addSeats(t, a)
	sid := codex.SessionID
	busy := func(sid string) bool {
		_, busy, _ := a.ThreadUse(sid, time.Now())
		return busy
	}
	seat, is, last := a.ThreadUse(sid, time.Now())
	if !seat || is || time.Since(last).Abs() > time.Minute {
		t.Fatalf("seat %v, busy %v, last %v", seat, is, last)
	}
	if seat, is, _ := a.ThreadUse("unknown", time.Now()); seat || is {
		t.Fatal("an unknown thread is used")
	}
	st := a.seats
	for name, set := range map[string]func(s *Seat, on bool){
		"pending": func(s *Seat, on bool) {
			s.Pending = nil
			if on {
				s.Pending = []SeatPending{{ID: "m", At: time.Now()}}
			}
		},
		"running": func(s *Seat, on bool) {
			delete(st.run, s.ID)
			if on {
				st.run[s.ID] = func() {}
			}
		},
		"deferred": func(s *Seat, on bool) { st.deferred[s.ID] = on },
		"joined":   func(s *Seat, on bool) { s.Joined = on },
	} {
		for _, on := range []bool{true, false} {
			st.mu.Lock()
			set(st.getLocked(codex.ID), on)
			st.mu.Unlock()
			if busy(sid) != on {
				t.Fatalf("%s %v: busy %v", name, on, !on)
			}
		}
	}
	if _, err := a.RegisterSession(SessionRequest{SessionID: "opened", Provider: ProviderCodex, Folder: dir}); err != nil {
		t.Fatal(err)
	}
	if !busy("opened") {
		t.Fatal("a thread open in a session is not busy")
	}

	a.ForgetThread(sid)
	runs := len(l.all())
	a.seatsDue(t.Context(), time.Now())
	time.Sleep(100 * time.Millisecond) // a turn would start on its own goroutine
	if s := seatByLabel(t, a, codex.Label); s.SessionID != "" || s.Status != SeatOffline || len(l.all()) != runs {
		t.Fatalf("after the deletion %+v, %d turns", s, len(l.all())-runs)
	}
	chat, err := a.NewProjectChat(nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.SendRequest(SendRequest{ChatID: chat.ID, AuthorKind: AuthorHuman, AskSeats: []string{codex.ID}, Body: "ещё раз"}); err != nil {
		t.Fatal(err)
	}
	a.seatsDue(t.Context(), time.Now())
	eventually(t, "a new thread", func() bool {
		s := seatByLabel(t, a, codex.Label)
		return s.SessionID != "" && s.SessionID != sid && s.Error == "" && !s.Dormant && s.Status != SeatRunning
	})
	if spec := l.all()[runs]; spec.ResumeID != "" || !strings.HasPrefix(spec.Prompt, SeatIntroPrefix) || !strings.Contains(spec.Prompt, "ещё раз") {
		t.Fatalf("the new thread's turn %+v", spec)
	}
}
