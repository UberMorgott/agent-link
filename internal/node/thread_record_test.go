package node

import (
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func openRecord(t *testing.T, path string) *ThreadRecord {
	t.Helper()
	return OpenThreadRecord(path, slog.New(slog.DiscardHandler))
}

func recorded(t *testing.T, r *ThreadRecord) []string {
	t.Helper()
	ids, err := r.IDs()
	if err != nil {
		t.Fatal(err)
	}
	return slices.Sorted(maps.Keys(ids))
}

// The record holds the Codex threads the node opened for its seats, on disk
// and also for a seat already gone; an archived thread leaves it.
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
	if got := recorded(t, openRecord(t, path)); !slices.Equal(got, []string{codex.SessionID}) {
		t.Fatalf("after the archive %v, want the replaced thread alone", got)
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
	r.set(true, []string{"adopted"})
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
	r.set(true, []string{"x"})
	if _, err := r.IDs(); err == nil {
		t.Fatal("an unreadable record was used")
	}
	if st, err := os.Stat(path); err != nil || !st.IsDir() {
		t.Fatalf("overwritten: %v", err)
	}
}
