package node

import (
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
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
// and also for a seat already gone; an archived one stays.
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
	if got := recorded(t, openRecord(t, path)); !slices.Equal(got, []string{codex.SessionID, "second"}) {
		t.Fatalf("after the archive %v", got)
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
	r.setSeated("adopted")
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
	r.setSeated("x")
	if _, err := r.Threads(); err == nil {
		t.Fatal("an unreadable record was used")
	}
	if st, err := os.Stat(path); err != nil || !st.IsDir() {
		t.Fatalf("overwritten: %v", err)
	}
	path = filepath.Join(t.TempDir(), "locked.json") // unreadable at the start alone
	r = openRecord(t, path)
	r.err = os.ErrPermission
	r.setSeated("x")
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
	r.setSeated("own")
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

// The list of ids of 0.6.88 is read whole: none of them counts as archived, and
// what is recorded of one since is kept with the rest.
func TestThreadRecordUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "seat_threads.json")
	if err := os.WriteFile(path, []byte(`["a","b"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	r := openRecord(t, path)
	if got, err := r.Threads(); err != nil || !reflect.DeepEqual(got, map[string]ThreadEntry{"a": {}, "b": {}}) {
		t.Fatalf("read %+v (%v)", got, err)
	}
	r.addTurn("a", "t1")
	r.addTurn("a", "")
	if got, err := openRecord(t, path).Threads(); err != nil || !reflect.DeepEqual(got, map[string]ThreadEntry{"a": {Turns: []string{"t1"}}, "b": {}}) {
		t.Fatalf("read again %+v (%v)", got, err)
	}
	// An archival counts until a seat goes on with the thread, not when the seat is
	// only there at the next start.
	at := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
	r.SetArchived(at, "a")
	r.SetArchived(at, "unknown")
	a := seatNode(t, t.TempDir(), t.TempDir(), &seatLauncher{})
	a.seats.mu.Lock()
	a.seats.seats = []*Seat{{ID: "s", Provider: ProviderCodex, SessionID: "a"}}
	a.seats.mu.Unlock()
	a.SetThreadRecord(openRecord(t, path))
	if e, _ := openRecord(t, path).Threads(); !e["a"].Archived.Equal(at) || len(e) != 2 {
		t.Fatalf("archived %+v", e)
	}
	a.bindSeat(Seat{ID: "s", Provider: ProviderCodex, SessionID: "a"}, "a")
	if e, _ := openRecord(t, path).Threads(); !e["a"].Archived.IsZero() || len(e["a"].Turns) != 1 {
		t.Fatalf("seated again %+v", e["a"])
	}
}

// breakRecord makes every save of r fail, until mend.
func breakRecord(t *testing.T, r *ThreadRecord) (mend func()) {
	t.Helper()
	path := r.path
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r.path = filepath.Join(file, "r.json")
	return func() { r.path = path }
}

// What is not on disk is not acted on: a record that cannot be saved gives no
// threads until it can.
func TestThreadRecordUnsaved(t *testing.T) {
	r := openRecord(t, filepath.Join(t.TempDir(), "r.json"))
	r.addTurn("a", "t1")
	now := time.Now()
	if r.Tick(now) || !r.Tick(now) {
		t.Fatal("the first look alone deletes nothing")
	}
	mend := breakRecord(t, r)
	r.SetArchived(now, "a")
	if _, err := r.Threads(); err == nil {
		t.Fatal("an unsaved record was used")
	}
	if r.Tick(now) {
		t.Fatal("an unsaved look counts")
	}
	mend()
	if got, err := r.Threads(); err != nil || got["a"].Archived.IsZero() {
		t.Fatalf("saved later: %+v (%v)", got, err)
	}
	if got, _ := openRecord(t, r.path).Threads(); got["a"].Archived.IsZero() {
		t.Fatalf("on disk %+v", got)
	}
}

// A clock that jumped, or an app that did not run, starts every countdown again.
func TestThreadRecordTick(t *testing.T) {
	now := time.Now()
	for name, c := range map[string]struct {
		at    time.Duration // after the last look, a day after the archival
		stamp time.Duration
		ok    bool
	}{
		"in time":           {at: 6 * time.Hour, ok: true},
		"two days ahead":    {at: 48 * time.Hour},
		"a jump forward":    {at: 31 * 24 * time.Hour},
		"back again":        {at: -time.Hour},
		"a stamp to come":   {at: 6 * time.Hour, stamp: 48 * time.Hour},
		"just within reach": {at: maxSweepGap, ok: true},
	} {
		r := openRecord(t, filepath.Join(t.TempDir(), "r.json"))
		r.setSeated("a", "seated")
		archived := now.Add(c.stamp - 24*time.Hour)
		r.SetArchived(archived, "a")
		r.f.Swept = wallTime(now)
		at := now.Add(c.at)
		if got := r.Tick(at); got != c.ok {
			t.Fatalf("%s: %v", name, got)
		}
		want := at
		if c.ok {
			want = archived
		}
		got, err := openRecord(t, r.path).Threads()
		a, seated := got["a"], got["seated"]
		if err != nil || !a.Counted.Equal(want) || !a.Archived.Equal(archived) || a.Keep != (c.stamp > 0) || !seated.Archived.IsZero() || !seated.Counted.IsZero() {
			t.Fatalf("%s: %+v (%v), want %v", name, got, err, want)
		}
		if c.stamp > 0 && !r.Tick(at.Add(time.Hour)) {
			t.Fatal("one stamp to come stops every later look")
		}
		if s := r.f.Swept.String() + r.f.Threads["a"].Counted.String(); strings.Contains(s, "m=") {
			t.Fatalf("a monotonic reading hides a jump: %s", s)
		}
	}
}

// A join is not confirmed before the thread is its person's on disk; one that was
// let in without that is marked at the next start.
func TestJoinNeedsRecord(t *testing.T) {
	dir := t.TempDir()
	a := seatNode(t, t.TempDir(), dir, &seatLauncher{})
	r := openRecord(t, filepath.Join(t.TempDir(), "r.json"))
	r.addTurn("own", "t1")
	a.SetThreadRecord(r)
	mend := breakRecord(t, r)
	if _, err := a.JoinSeat(ProviderCodex, "own"); err == nil || len(a.Seats()) != 0 {
		t.Fatalf("joined without the record: %v, %+v", err, a.Seats())
	}
	if _, err := a.JoinSeat(ProviderClaude, "claude"); err != nil {
		t.Fatalf("no Codex thread needs the record: %v", err)
	}
	mend()
	if _, err := a.JoinSeat(ProviderCodex, "own"); err != nil {
		t.Fatal(err)
	}
	if got := openRecord(t, r.path).f.Threads["own"]; !got.Theirs {
		t.Fatalf("on disk %+v", got)
	}
	breakRecord(t, r)
	r.dirty = true
	if _, err := a.JoinSeat(ProviderCodex, "own"); err == nil {
		t.Fatal("joined again without the record")
	}
	old := openRecord(t, filepath.Join(t.TempDir(), "old.json"))
	old.addTurn("own", "t1")
	a.SetThreadRecord(old)
	if got := openRecord(t, old.path).f.Threads["own"]; !got.Theirs {
		t.Fatalf("after the start %+v", got)
	}
}

// When a seats file was moved aside as corrupt, now or while the record could not
// be saved, the threads recorded by then are left alone for good, and the ones
// recorded since are not. So are those of a project without a binding.
func TestLostSeats(t *testing.T) {
	p, data := newTestProject(t), t.TempDir()
	if err := os.WriteFile(filepath.Join(data, "seats.json"), []byte(`[{"id"`), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "r.json")
	start := func(r *ThreadRecord) {
		t.Helper()
		newProjectNodeAt(t, "morgott", p, data, listen(t), nil).SetThreadRecord(r)
	}
	r := openRecord(t, path)
	r.setSeated("old", "older")
	breakRecord(t, r)
	start(r)
	if _, err := r.Threads(); err == nil {
		t.Fatal("used before it is saved")
	}
	r = openRecord(t, path) // the app ended: the next start knows of it still
	start(r)
	if got := recorded(t, r); len(got) != 0 {
		t.Fatalf("threads of unknown seats: %v", got)
	}
	r.setSeated("old", "new")
	r = openRecord(t, path)
	start(r)
	if got := recorded(t, r); !slices.Equal(got, []string{"new"}) {
		t.Fatalf("recorded %v", got)
	}

	// The seats file vanished without a trace: once more nobody knows its seats.
	seats := filepath.Join(data, "seats.json")
	if err := os.WriteFile(seats, []byte("[]"), 0o600); err != nil {
		t.Fatal(err)
	}
	start(r)
	if err := os.Remove(seats); err != nil {
		t.Fatal(err)
	}
	r = openRecord(t, path)
	start(r)
	if got := recorded(t, r); len(got) != 0 {
		t.Fatalf("threads of vanished seats: %v", got)
	}
	r.setSeated("newer")
	start(r) // dealt with
	if got := recorded(t, r); !slices.Equal(got, []string{"newer"}) {
		t.Fatalf("recorded %v", got)
	}

	unbound := t.TempDir()
	r.setSeated("unbound")
	if err := os.WriteFile(filepath.Join(unbound, "seats.json"), []byte(`[{"id":"s","provider":"codex","session_id":"unbound"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	r.KeepStored(unbound)
	r.KeepStored(t.TempDir())
	if got := recorded(t, r); !slices.Equal(got, []string{"newer"}) {
		t.Fatalf("recorded %v", got)
	}
	if err := os.WriteFile(filepath.Join(unbound, "seats.json"), []byte(`[{`), 0o600); err != nil {
		t.Fatal(err)
	}
	r.KeepStored(unbound)
	if got := recorded(t, r); len(got) != 0 {
		t.Fatalf("recorded %v", got)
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

func TestThreadRecordElapsed(t *testing.T) {
	r := openRecord(t, filepath.Join(t.TempDir(), "r.json"))
	now := time.Now()
	r.Tick(now)
	if _, ok := r.Steady(now.Add(5 * time.Hour)); !ok {
		t.Fatal("steady clock rejected between six-hour sweeps")
	}
	if _, ok := r.Steady(now.Add(5 * time.Hour).Round(0)); ok {
		t.Fatal("stale wall time trusted without a monotonic sample")
	}
	// Simulate a wall-clock advance of 10 minutes with no elapsed time.
	r.f.Swept = wallTime(now.Add(-10 * time.Minute))
	if _, ok := r.Steady(now); ok || r.Tick(now) {
		t.Fatal("short clock jump accepted")
	}
	if since, ok := r.Steady(now); !ok || !since.Equal(now) {
		t.Fatalf("clock did not restart: %v, %v", since, ok)
	}
}
