package app

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/UberMorgott/agent-link/internal/node"
)

// sweepRunner is a seatRunner that sweeps orphan threads: it reports which
// of candidates keep keeps, archiving the rest.
type sweepRunner struct {
	seatRunner
	candidates []string
	before     time.Time
	calls      int
}

func (r *sweepRunner) ArchiveOrphanSessions(_ context.Context, keep func(string) bool, before time.Time) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	r.before = before
	var out []string
	for _, id := range r.candidates {
		if !keep(id) {
			out = append(out, id)
		}
	}
	return out, nil
}

func (r *sweepRunner) sweeps() (calls int, before time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls, r.before
}

// addCodexSeat adds a Codex seat to a new local project and waits for its
// thread, codex-1.
func addCodexSeat(t *testing.T, h *harness) (pid, seat string) {
	t.Helper()
	site := localProjectForTest(t, h, "Сайт", t.TempDir())
	var codex node.SeatView
	if code, raw := h.api(t, http.MethodPost, "projects/"+site.ID+"/seats", map[string]any{"provider": "codex"}, &codex); code != http.StatusOK {
		t.Fatalf("add codex: %d %s", code, raw)
	}
	eventuallyApp(t, "the seat's session", func() bool {
		keep, ok := h.app.seatSessions()
		return ok && keep["codex-1"]
	})
	return site.ID, codex.ID
}

// restartSweeper stops h's app and starts another on its data.
func restartSweeper(t *testing.T, h *harness, runner *sweepRunner) *App {
	t.Helper()
	h.app.Stop()
	a, err := New(h.path, nil)
	if err != nil {
		t.Fatal(err)
	}
	a.Discovery, a.Launcher = false, runner
	t.Cleanup(a.Stop)
	if err := a.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	return a
}

// An instance with an empty data folder archives nothing: every seat thread in
// the shared CODEX_HOME is another instance's.
func TestSweepSeatThreadsEmptyData(t *testing.T) {
	runner := &sweepRunner{candidates: []string{"foreign-1", "foreign-2"}}
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = runner })
	if got := h.app.sweepSeatThreads(t.Context(), time.Now()); len(got) != 0 {
		t.Fatalf("archived %v", got)
	}
}

// The sweep keeps every live seat's thread and another instance's, and
// archives its own orphan idle for threadSweepIdle, also after a restart; it
// waits while a binding's context does not run.
func TestSweepSeatThreadsOwnOrphansOnly(t *testing.T) {
	runner := &sweepRunner{candidates: []string{"codex-1", "foreign-1"}}
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = runner })
	pid, seat := addCodexSeat(t, h)
	now := time.Now()
	if got := h.app.sweepSeatThreads(t.Context(), now); len(got) != 0 {
		t.Fatalf("archived %v with a live seat", got)
	}
	// The runner archives no closed seat's thread: it is an orphan now.
	if err := h.app.projects[pid].n.RemoveSeat(seat); err != nil {
		t.Fatal(err)
	}
	a := restartSweeper(t, h, runner)
	// A binding whose context does not run: no sweep.
	a.mu.Lock()
	c := a.projects[pid]
	delete(a.projects, pid)
	a.mu.Unlock()
	got := a.sweepSeatThreads(t.Context(), now)
	a.mu.Lock()
	a.projects[pid] = c
	a.mu.Unlock()
	if calls, _ := runner.sweeps(); got != nil || calls != 0 {
		t.Fatalf("swept without a context: %v (%d calls)", got, calls)
	}
	if got := a.sweepSeatThreads(t.Context(), now); !slices.Equal(got, []string{"codex-1"}) {
		t.Fatalf("archived %v, want the own orphan alone", got)
	}
	if _, before := runner.sweeps(); !before.Equal(now.Add(-threadSweepIdle)) {
		t.Fatalf("before %v", before)
	}
	// The archived thread left the record.
	if ids, err := a.threads.IDs(); err != nil || len(ids) != 0 {
		t.Fatalf("record after the sweep %v, %v", ids, err)
	}
}

// A corrupt or unreadable record archives nothing, not even a thread it held.
func TestSweepSeatThreadsBadRecord(t *testing.T) {
	for name, spoil := range map[string]func(path string) error{
		"corrupt": func(path string) error { return os.WriteFile(path, []byte(`["codex-1"`), 0o600) },
		"missing": os.Remove,
		"unreadable": func(path string) error {
			return errors.Join(os.Remove(path), os.Mkdir(path, 0o700))
		},
	} {
		t.Run(name, func(t *testing.T) {
			runner := &sweepRunner{candidates: []string{"codex-1", "foreign-1"}}
			h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = runner })
			pid, seat := addCodexSeat(t, h)
			if err := h.app.projects[pid].n.RemoveSeat(seat); err != nil {
				t.Fatal(err)
			}
			h.app.Stop()
			if err := spoil(filepath.Join(h.app.dataRoot(), "seat_threads.json")); err != nil {
				t.Fatal(err)
			}
			a := restartSweeper(t, h, runner)
			if got := a.sweepSeatThreads(t.Context(), time.Now()); len(got) != 0 {
				t.Fatalf("archived %v", got)
			}
		})
	}
}
