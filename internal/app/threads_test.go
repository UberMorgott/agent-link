package app

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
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

func (r *sweepRunner) ArchiveOrphanSessions(_ context.Context, keep func(string) bool, before time.Time, claim node.ArchiveClaim) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	r.before = before
	var out []string
	for _, id := range r.candidates {
		if keep(id) {
			continue
		}
		if release, ok := claim(id); ok {
			out = append(out, id)
			release()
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
	// The archived thread stays on record, for its deletion, and is not archived
	// again when a person brings it back.
	if ids, err := a.threads.Threads(); err != nil || len(ids) != 1 || !ids["codex-1"].Archived || ids["codex-1"].Gone.IsZero() {
		t.Fatalf("record after the sweep %+v, %v", ids, err)
	}
	if got := a.sweepSeatThreads(t.Context(), now); len(got) != 0 {
		t.Fatalf("archived %v again", got)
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

// archiveRunner is a seatRunner that archives closed seats' threads.
type archiveRunner struct {
	seatRunner
	archived []string
	// starting runs before the claims (Codex starts), during within one (its
	// request runs); unarchive is what bringing a thread back answers.
	starting, during func()
	unarchive        error
	back             []string // the threads brought back
}

func (r *archiveRunner) ArchiveSessions(_ context.Context, _ string, ids []string, claim node.ArchiveClaim) error {
	if r.starting != nil {
		r.starting()
	}
	for _, id := range ids {
		release, ok := claim(id)
		if !ok {
			continue
		}
		if r.during != nil {
			r.during()
		}
		r.mu.Lock()
		r.archived = append(r.archived, id)
		r.mu.Unlock()
		release()
	}
	return nil
}

func (r *archiveRunner) UnarchiveSession(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.unarchive == nil {
		r.back = append(r.back, id)
	}
	return r.unarchive
}

func (r *archiveRunner) moved() (archived, back []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.archived), slices.Clone(r.back)
}

// A thread that a seat of any context has, managed or joined, is not archived
// when another context's seat goes, nor while a context does not run (nobody can
// tell); and a managed session joins no chat of any context.
func TestSessionOfAnyContextIsKept(t *testing.T) {
	runner := &archiveRunner{}
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = runner })
	remove := func(pid, seat string, want ...string) {
		t.Helper()
		n := h.app.projects[pid].n
		if err := n.RemoveSeat(seat); err != nil {
			t.Fatal(err)
		}
		if !n.WaitArchives(10 * time.Second) {
			t.Fatal("an archival is still pending")
		}
		runner.mu.Lock()
		defer runner.mu.Unlock()
		if !slices.Equal(runner.archived, want) {
			t.Fatalf("archived %v, want %v", runner.archived, want)
		}
	}
	add := func() (pid, seat string) { // the runner's Codex thread is codex-1 in every project
		t.Helper()
		pid, seat = addCodexSeat(t, h)
		eventuallyApp(t, "the seat's own thread", func() bool { return slices.Contains(h.app.projects[pid].n.SeatSessions(), "codex-1") })
		return pid, seat
	}
	three, seatThree := add()
	four, seatFour := add()
	remove(three, seatThree)
	h.app.mu.Lock()
	c := h.app.projects[three]
	delete(h.app.projects, three)
	h.app.mu.Unlock()
	remove(four, seatFour)
	h.app.mu.Lock()
	h.app.projects[three] = c
	h.app.mu.Unlock()
	if ids, err := h.app.threads.Threads(); err != nil || len(ids) != 1 {
		t.Fatalf("the sweep would never take it: %v, %v", ids, err)
	}
	five, seatFive := add()
	remove(five, seatFive, "codex-1") // the last one
	one, seatOne := add()
	bindings := len(h.app.s.Bindings)
	h.wantCode(t, "/join", map[string]any{"session_id": "codex-1", "source": "codex", "folder": repoDir(t)}, http.StatusConflict, "join_managed")
	if got := len(h.app.s.Bindings); got != bindings {
		t.Fatalf("a refused join left %d bindings, want %d", got, bindings)
	}
	two := localProjectForTest(t, h, "Б", t.TempDir()).ID
	joined, err := h.app.projects[two].n.JoinSeat(node.ProviderCodex, "codex-1") // as data of an app that let it in
	if err != nil {
		t.Fatal(err)
	}
	remove(one, seatOne, "codex-1")
	remove(two, joined.ID, "codex-1")
	six, seatSix := add()
	remove(six, seatSix, "codex-1") // a person joined with it: theirs for good
}

// A person's session that joins with a closed seat's thread while Codex starts
// for the archival keeps its thread: ownership is asked again at the request.
// It stays theirs when they have left again by then.
func TestJoinBeforeArchiveRequest(t *testing.T) {
	for _, leaves := range []bool{false, true} {
		t.Run("leaves="+strconv.FormatBool(leaves), func(t *testing.T) {
			runner := &archiveRunner{}
			h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = runner })
			pid, seat := addCodexSeat(t, h)
			me := map[string]any{"session_id": "codex-1", "source": "codex", "folder": repoDir(t)}
			runner.starting = func() {
				joinAs(t, h, me)
				if !leaves {
					return
				}
				if code, raw := h.do(t, http.MethodPost, "/leave", jsonOf(t, me), nil); code != http.StatusOK {
					t.Errorf("leave: %d %s", code, raw)
				}
			}
			n := h.app.projects[pid].n
			if err := n.RemoveSeat(seat); err != nil {
				t.Fatal(err)
			}
			if !n.WaitArchives(10 * time.Second) {
				t.Fatal("an archival is still pending")
			}
			if archived, back := runner.moved(); len(archived)+len(back) != 0 {
				t.Fatalf("archived %v, brought back %v", archived, back)
			}
		})
	}
}

// No archival begins while a join is on its way to its seat; a join that failed
// leaves the thread to the next one.
func TestFailedJoinLeavesArchive(t *testing.T) {
	runner := &archiveRunner{}
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = runner })
	pid, seat := addCodexSeat(t, h)
	release, err := h.app.takeThread(t.Context(), "codex-1")
	if err != nil {
		t.Fatal(err)
	}
	n := h.app.projects[pid].n
	if err := n.RemoveSeat(seat); err != nil {
		t.Fatal(err)
	}
	if !n.WaitArchives(10 * time.Second) {
		t.Fatal("an archival is still pending")
	}
	if archived, _ := runner.moved(); len(archived) != 0 {
		t.Fatalf("a joining session's thread is archived: %v", archived)
	}
	release()
	if release, ok := h.app.claimArchive("codex-1"); !ok {
		t.Fatal("a failed join keeps its thread for good")
	} else {
		release()
	}
}

// A join that comes while its thread is being archived waits for that, a bounded
// time, and gets the thread back from the archive or a clear refusal; other
// sessions join meanwhile, the ones that share its owner lock too.
func TestJoinDuringArchiveRequest(t *testing.T) {
	runner := &archiveRunner{}
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = runner })
	pid, seat := addCodexSeat(t, h)
	dir := repoDir(t)
	asked, end := make(chan struct{}), make(chan struct{})
	runner.during = func() { close(asked); <-end }
	n := h.app.projects[pid].n
	if err := n.RemoveSeat(seat); err != nil {
		t.Fatal(err)
	}
	<-asked
	other := ""
	for i := 0; other == ""; i++ {
		if id := "s-" + strconv.Itoa(i); h.app.ownerLock(id) == h.app.ownerLock("codex-1") {
			other = id
		}
	}
	me := map[string]any{"session_id": "codex-1", "source": "codex", "folder": dir}
	h.app.joinWait = 50 * time.Millisecond
	h.wantCode(t, "/join", me, http.StatusConflict, "join_archiving")
	h.app.joinWait = 0
	type answer struct {
		code int
		raw  string
	}
	joined := make(chan answer, 1)
	go func() {
		code, raw := h.do(t, http.MethodPost, "/join", jsonOf(t, me), nil)
		joined <- answer{code, raw}
	}()
	joinAs(t, h, map[string]any{"session_id": other, "source": "claude", "folder": dir})
	select {
	case got := <-joined:
		t.Fatalf("joined during the archival: %+v", got)
	case <-time.After(50 * time.Millisecond):
	}
	runner.mu.Lock()
	runner.unarchive = errors.New("codex is gone")
	runner.mu.Unlock()
	close(end)
	if got := <-joined; got.code != http.StatusConflict || !strings.Contains(got.raw, `"join_archived"`) {
		t.Fatalf("a thread that stays archived: %+v", got)
	}
	runner.mu.Lock()
	runner.unarchive = nil
	runner.mu.Unlock()
	joinAs(t, h, me)
	joinAs(t, h, me) // it is back: nothing more to do
	if archived, back := runner.moved(); !slices.Equal(archived, []string{"codex-1"}) || !slices.Equal(back, archived) {
		t.Fatalf("archived %v, brought back %v", archived, back)
	}
	if !n.WaitArchives(10 * time.Second) {
		t.Fatal("an archival is still pending")
	}
}

// While a project does not run, its stored seats tell whether a session is one
// it resumes later: then, or when they cannot be read, the session joins nowhere.
func TestJoinWhileProjectDoesNotRun(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &archiveRunner{} })
	pid, _ := addCodexSeat(t, h)
	dir := repoDir(t)
	path := filepath.Join(h.app.projectDir(pid), "seats.json")
	h.app.mu.Lock()
	c := h.app.projects[pid]
	delete(h.app.projects, pid)
	h.app.s.Bindings[h.app.bindingIndex(pid)].Alias = "Сайт"
	h.app.mu.Unlock()
	t.Cleanup(func() {
		h.app.mu.Lock()
		h.app.projects[pid] = c
		h.app.mu.Unlock()
	})
	managed := map[string]any{"session_id": "codex-1", "source": "codex", "folder": dir}
	mine := func(id string) map[string]any {
		return map[string]any{"session_id": id, "source": "claude", "folder": dir}
	}
	h.wantCode(t, "/join", managed, http.StatusConflict, "join_managed")
	joinAs(t, h, mine("mine-1"))
	stored, err := os.ReadFile(path) //nolint:gosec // G304: the test's own folder
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("[{"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.wantCode(t, "/join", mine("mine-2"), http.StatusConflict, "join_unknown")
	if _, raw := h.do(t, http.MethodPost, "/join", jsonOf(t, mine("mine-2")), nil); !strings.Contains(raw, "«Сайт»") {
		t.Fatalf("the refusal names no project: %s", raw)
	}
	// The project's own start moved the corrupt file aside.
	if err := os.Rename(path, path+".bad"); err != nil {
		t.Fatal(err)
	}
	h.wantCode(t, "/join", mine("mine-2"), http.StatusConflict, "join_unknown")
	if err := os.Remove(path + ".bad"); err != nil { // a project that never had a seat
		t.Fatal(err)
	}
	joinAs(t, h, mine("mine-2"))
	if err := os.WriteFile(path, stored, 0o600); err != nil {
		t.Fatal(err)
	}
}

// deleteRunner is a sweepRunner that deletes threads: every one it is asked for
// under its claim, or fail. during runs between the two questions.
type deleteRunner struct {
	sweepRunner
	fail    error
	during  func()
	asked   []string
	deleted []string
	limit   time.Time // of the last one
}

func (r *deleteRunner) DeleteSession(_ context.Context, id string, before time.Time, claim node.ArchiveClaim, still func() bool) (bool, error) {
	r.asked, r.limit = append(r.asked, id), before
	release, ok := claim(id)
	if !ok {
		return false, nil
	}
	defer release()
	if r.during != nil {
		r.during()
	}
	if !still() || r.fail != nil {
		return false, r.fail
	}
	r.deleted = append(r.deleted, id)
	return true, nil
}

const day = 24 * time.Hour

func deleteHarness(t *testing.T) (*harness, *deleteRunner) {
	t.Helper()
	runner := &deleteRunner{}
	return projectsHarness(t, "alice", "", func(a *App) { a.Launcher = runner }), runner
}

// A thread is deleted once its seat is gone for threadGoneFor, counted from the
// removal, and leaves the record; one that Codex keeps stays on it.
func TestDeleteThreadOfGoneSeat(t *testing.T) {
	h, runner := deleteHarness(t)
	pid, seat := addCodexSeat(t, h)
	if err := h.app.projects[pid].n.RemoveSeat(seat); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, early := range []time.Duration{-day, 0, threadGoneFor - time.Hour} {
		if got := h.app.deleteDeadThreads(t.Context(), now.Add(early)); len(got)+len(runner.asked) != 0 {
			t.Fatalf("after %v: deleted %v, asked for %v", early, got, runner.asked)
		}
	}
	later := now.Add(threadGoneFor + time.Hour)
	runner.fail = errors.New("already has an active writer")
	if got := h.app.deleteDeadThreads(t.Context(), later); len(got) != 0 {
		t.Fatalf("deleted %v", got)
	}
	if ids, err := h.app.threads.Threads(); err != nil || len(ids) != 1 || !slices.Equal(runner.asked, []string{"codex-1"}) {
		t.Fatalf("recorded %v (%v), asked for %v", ids, err, runner.asked)
	}
	runner.fail = nil
	if got := h.app.deleteDeadThreads(t.Context(), later); !slices.Equal(got, []string{"codex-1"}) || !runner.limit.Equal(later.Add(-threadGoneFor)) {
		t.Fatalf("deleted %v, idle since %v", got, runner.limit)
	}
	if ids, err := h.app.threads.Threads(); err != nil || len(ids) != 0 {
		t.Fatalf("recorded %v (%v)", ids, err)
	}
}

// The record of 0.6.88 dates nothing: its threads without a seat count from the
// first sweep that sees them so, one whose seat lives from no time at all.
func TestDeleteAfterUpgrade(t *testing.T) {
	h, _ := deleteHarness(t)
	addCodexSeat(t, h)
	h.app.Stop()
	path := filepath.Join(h.app.dataRoot(), "seat_threads.json")
	if err := os.WriteFile(path, []byte(`["codex-1","orphan"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := &deleteRunner{}
	a, err := New(h.path, nil)
	if err != nil {
		t.Fatal(err)
	}
	a.Discovery, a.Launcher = false, runner
	t.Cleanup(a.Stop)
	if err := a.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	seen := time.Now().Add(20 * day) // the app may start long after the upgrade
	for _, at := range []time.Time{seen, seen.Add(threadGoneFor - time.Hour)} {
		a.sweepSeatThreads(t.Context(), at)
		if got := a.deleteDeadThreads(t.Context(), at); len(got)+len(runner.asked) != 0 {
			t.Fatalf("at %v: deleted %v, asked for %v", at, got, runner.asked)
		}
	}
	if ids, err := a.threads.Threads(); err != nil || len(ids) != 2 || !ids["codex-1"].Gone.IsZero() {
		t.Fatalf("recorded %+v (%v)", ids, err)
	}
	if got := a.deleteDeadThreads(t.Context(), seen.Add(threadGoneFor+time.Hour)); !slices.Equal(got, []string{"orphan"}) {
		t.Fatalf("deleted %v", got)
	}
}

// A seat's thread goes once the seat was not used for threadUnusedFor and nothing
// waits for it; the seat stays, without a thread.
func TestDeleteThreadOfUnusedSeat(t *testing.T) {
	h, runner := deleteHarness(t)
	pid, seat := addCodexSeat(t, h)
	n := h.app.projects[pid].n
	eventuallyApp(t, "the end of the seat's turn", func() bool { return n.Seats()[0].Status == node.SeatOffline })
	now := time.Now()
	if got := h.app.deleteDeadThreads(t.Context(), now.Add(threadUnusedFor-time.Hour)); len(got)+len(runner.asked) != 0 {
		t.Fatalf("deleted %v too early", got)
	}
	later := now.Add(threadUnusedFor + time.Hour)
	// A message that comes while Codex looks at the thread keeps it.
	if _, err := n.StopSeat(seat); err != nil {
		t.Fatal(err)
	}
	runner.during = func() {
		chat, err := n.NewProjectChat(nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := n.SendRequest(node.SendRequest{ChatID: chat.ID, AuthorKind: node.AuthorHuman, AskSeats: []string{seat}, Body: "ещё"}); err != nil {
			t.Fatal(err)
		}
	}
	if got := h.app.deleteDeadThreads(t.Context(), later); len(got) != 0 || len(runner.asked) != 1 {
		t.Fatalf("deleted %v, asked for %v", got, runner.asked)
	}
	// It waits for the stopped seat: the thread is not even asked for.
	if got := h.app.deleteDeadThreads(t.Context(), later); len(got) != 0 || len(runner.asked) != 1 {
		t.Fatalf("deleted %v, asked for %v", got, runner.asked)
	}
	runner.during = nil
	if _, err := n.StartSeat(seat, false); err != nil {
		t.Fatal(err)
	}
	eventuallyApp(t, "the answer", func() bool { s := n.Seats()[0]; return len(s.Pending) == 0 && s.Status == node.SeatOffline })
	later = later.Add(time.Hour)
	own := h.app.threads
	h.app.threads = node.OpenThreadRecord(filepath.Join(t.TempDir(), "other.json"), h.app.log)
	if _, dead := h.app.deadThread("codex-1", later); dead {
		t.Fatal("a thread off the record is dead")
	}
	h.app.threads = own
	if got := h.app.deleteDeadThreads(t.Context(), later); !slices.Equal(got, []string{"codex-1"}) || !runner.limit.Equal(later.Add(-threadUnusedFor)) {
		t.Fatalf("deleted %v, idle since %v", got, runner.limit)
	}
	if s := n.Seats(); len(s) != 1 || s[0].SessionID != "" || !s[0].Dormant {
		t.Fatalf("seats %+v", s)
	}
}

// Nothing is deleted while a context does not run or the record is unreadable,
// nor a thread that a session joins with now, joined with before, or that is not
// on record; an old Codex ends the run, and one run looks at a few threads only.
func TestDeleteGuards(t *testing.T) {
	h, runner := deleteHarness(t)
	pid, seat := addCodexSeat(t, h)
	if err := h.app.projects[pid].n.RemoveSeat(seat); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(threadGoneFor + time.Hour)
	none := func(what string, asked int) {
		t.Helper()
		if got := h.app.deleteDeadThreads(t.Context(), later); len(got) != 0 || len(runner.asked) != asked {
			t.Fatalf("%s: deleted %v, asked for %v", what, got, runner.asked)
		}
		runner.asked = nil
	}
	h.app.mu.Lock()
	c := h.app.projects[pid]
	delete(h.app.projects, pid)
	h.app.mu.Unlock()
	none("a context does not run", 0)
	h.app.mu.Lock()
	h.app.projects[pid] = c
	h.app.mu.Unlock()

	release, err := h.app.takeThread(t.Context(), "codex-1")
	if err != nil {
		t.Fatal(err)
	}
	none("a session joins with it", 1)
	release()

	good := h.app.threads
	h.app.threads = node.OpenThreadRecord(t.TempDir(), h.app.log)
	none("an unreadable record", 0)
	h.app.threads = good

	runner.fail = node.ErrCodexOld
	good.SetGone(time.Time{}, "codex-1")
	path := filepath.Join(t.TempDir(), "many.json")
	if err := os.WriteFile(path, []byte(`["1","2","3","4","5","6","7"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	many := node.OpenThreadRecord(path, h.app.log)
	many.SetGone(time.Now(), "1", "2", "3", "4", "5", "6", "7")
	h.app.threads = many
	none("an old Codex", 1)
	runner.fail = nil
	if got := h.app.deleteDeadThreads(t.Context(), later); len(got) != threadDeletes {
		t.Fatalf("one run deleted %v", got)
	}
	h.app.threads = good

	good.SetGone(time.Now(), "codex-1")
	me := map[string]any{"session_id": "codex-1", "source": "codex", "folder": repoDir(t)}
	runner.asked = nil
	joinAs(t, h, me)
	none("a joined session's", 0)
	if code, raw := h.do(t, http.MethodPost, "/leave", jsonOf(t, me), nil); code != http.StatusOK {
		t.Fatalf("leave: %d %s", code, raw)
	}
	later = later.Add(100 * day)
	none("its person left", 0)
}

// A thread two seats had counts from the removal of the last of them.
func TestDeleteCountsFromLastSeat(t *testing.T) {
	h, runner := deleteHarness(t)
	one, seatOne := addCodexSeat(t, h)
	two, seatTwo := addCodexSeat(t, h) // the runner's thread is codex-1 in every project
	eventuallyApp(t, "the second seat's thread", func() bool { return slices.Contains(h.app.projects[two].n.SeatSessions(), "codex-1") })
	if err := h.app.projects[one].n.RemoveSeat(seatOne); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	h.app.sweepSeatThreads(t.Context(), now)
	if ids, _ := h.app.threads.Threads(); !ids["codex-1"].Gone.IsZero() {
		t.Fatalf("a seated thread is gone since %v", ids["codex-1"].Gone)
	}
	if got := h.app.deleteDeadThreads(t.Context(), now.Add(threadGoneFor+time.Hour)); len(got)+len(runner.asked) != 0 {
		t.Fatalf("deleted %v of a seat", got)
	}
	if err := h.app.projects[two].n.RemoveSeat(seatTwo); err != nil {
		t.Fatal(err)
	}
	if ids, _ := h.app.threads.Threads(); ids["codex-1"].Gone.Before(now) {
		t.Fatalf("gone since %v", ids["codex-1"].Gone)
	}
}
