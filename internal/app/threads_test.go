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

	"github.com/UberMorgott/agent-link/internal/config"
	"github.com/UberMorgott/agent-link/internal/node"
)

// sweepRunner is a seatRunner that sweeps orphan threads: it reports which
// of candidates keep keeps, archiving the rest.
type sweepRunner struct {
	seatRunner
	candidates []string
	before     time.Time
	calls      int
	// note, when set, hears each archived thread (the launcher notes it on the record).
	note func(id string)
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
			if r.note != nil {
				r.note(id)
			}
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
	runner.note = func(id string) { a.threads.SetArchived(now, id) }
	if got := a.sweepSeatThreads(t.Context(), now); !slices.Equal(got, []string{"codex-1"}) {
		t.Fatalf("archived %v, want the own orphan alone", got)
	}
	if _, before := runner.sweeps(); !before.Equal(now.Add(-threadSweepIdle)) {
		t.Fatalf("before %v", before)
	}
	// The archived thread stays on record, for its deletion, and is not archived
	// again when a person brings it back.
	if ids, err := a.threads.Threads(); err != nil || len(ids) != 1 || !ids["codex-1"].Archived.Equal(now) {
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
// that is still dead, or fail. during runs before that is asked, request while
// the deletion runs.
type deleteRunner struct {
	sweepRunner
	fail            error
	during, request func()
	asked           []string
}

func (r *deleteRunner) DeleteSession(_ context.Context, id string, still func() bool) (bool, error) {
	r.asked = append(r.asked, id)
	if r.during != nil {
		r.during()
	}
	if !still() || r.fail != nil {
		return false, r.fail
	}
	if r.request != nil {
		r.request()
	}
	return r.fail == nil, r.fail
}

const day = 24 * time.Hour

func deleteHarness(t *testing.T) (*harness, *deleteRunner) {
	t.Helper()
	runner := &deleteRunner{}
	return projectsHarness(t, "alice", "", func(a *App) { a.Launcher = runner }), runner
}

// ticks is the clock of a run at at; the runs before it, a day apart since from,
// keep the clock trusted.
func ticks(a *App, from, at time.Time) func() time.Time {
	for d := from; d.Before(at); d = d.Add(day) {
		a.threads.Tick(d)
	}
	return func() time.Time { return at }
}

// deletesAt runs a deletion at at, with runs every day since from.
func deletesAt(t *testing.T, a *App, from, at time.Time) []string {
	t.Helper()
	return a.deleteDeadThreads(t.Context(), ticks(a, from, at))
}

// A thread is deleted once agent-link archived it threadArchivedFor ago, and
// leaves the record; one that Codex keeps, or that agent-link did not archive,
// stays on it.
func TestDeleteArchivedThread(t *testing.T) {
	h, runner := deleteHarness(t)
	pid, seat := addCodexSeat(t, h)
	if err := h.app.projects[pid].n.RemoveSeat(seat); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if got := deletesAt(t, h.app, now, now.Add(100*day)); len(got)+len(runner.asked) != 0 {
		t.Fatalf("deleted %v, asked for %v, which is not archived", got, runner.asked)
	}
	now = now.Add(100 * day)
	h.app.threads.SetArchived(now, "codex-1")
	for _, early := range []time.Duration{0, threadArchivedFor - time.Hour} {
		if got := deletesAt(t, h.app, now, now.Add(early)); len(got)+len(runner.asked) != 0 {
			t.Fatalf("after %v: deleted %v, asked for %v", early, got, runner.asked)
		}
	}
	later := now.Add(threadArchivedFor)
	runner.fail = errors.New("already has an active writer")
	if got := deletesAt(t, h.app, later, later); len(got) != 0 {
		t.Fatalf("deleted %v", got)
	}
	if ids, err := h.app.threads.Threads(); err != nil || len(ids) != 1 || !slices.Equal(runner.asked, []string{"codex-1"}) {
		t.Fatalf("recorded %v (%v), asked for %v", ids, err, runner.asked)
	}
	runner.fail = nil
	if got := deletesAt(t, h.app, later, later); !slices.Equal(got, []string{"codex-1"}) {
		t.Fatalf("deleted %v", got)
	}
	if ids, err := h.app.threads.Threads(); err != nil || len(ids) != 0 {
		t.Fatalf("recorded %v (%v)", ids, err)
	}
}

// A clock that jumps deletes nothing: not in the run that sees it, nor when it
// jumps, or is put right, within a run.
func TestDeleteClock(t *testing.T) {
	h, runner := deleteHarness(t)
	pid, seat := addCodexSeat(t, h)
	if err := h.app.projects[pid].n.RemoveSeat(seat); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	h.app.threads.Tick(now)
	h.app.threads.SetArchived(now, "codex-1")
	jumped := now.Add(31 * day)
	for _, at := range []time.Time{jumped, jumped.Add(time.Hour), now.Add(time.Hour)} { // forward, and back again
		if got := h.app.deleteDeadThreads(t.Context(), func() time.Time { return at }); len(got)+len(runner.asked) != 0 {
			t.Fatalf("at %v: deleted %v, asked for %v", at, got, runner.asked)
		}
	}
	due := now.Add(threadArchivedFor + time.Hour)
	for _, during := range []time.Time{due.Add(-31 * day), due.Add(-2 * time.Hour), due.Add(2 * time.Hour)} {
		clock := ticks(h.app, now.Add(time.Hour), due)
		runner.during = func() { clock = func() time.Time { return during } }
		runner.asked = nil
		if got := h.app.deleteDeadThreads(t.Context(), func() time.Time { return clock() }); len(got) != 0 || len(runner.asked) != 1 {
			t.Fatalf("the clock went to %v: deleted %v, asked for %v", during, got, runner.asked)
		}
	}
	runner.during = nil
	if got := deletesAt(t, h.app, due, due); len(got) != 1 {
		t.Fatalf("deleted %v by a clock that is right", got)
	}
}

// The list of 0.6.88 loses nothing: its threads without a seat are archived, and
// the seats that live, or are stored in a project without a binding, keep theirs.
func TestDeleteAfterUpgrade(t *testing.T) {
	h, _ := deleteHarness(t)
	addCodexSeat(t, h)
	h.app.Stop()
	path := filepath.Join(h.app.dataRoot(), "seat_threads.json")
	if err := os.WriteFile(path, []byte(`["codex-1","orphan","unbound"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	pid, err := config.NewProjectID()
	if err != nil {
		t.Fatal(err)
	}
	unbound := h.app.projectDir(pid)
	if err := errors.Join(os.MkdirAll(unbound, 0o700), os.WriteFile(filepath.Join(unbound, "seats.json"),
		[]byte(`[{"id":"s","provider":"codex","session_id":"unbound"}]`), 0o600)); err != nil {
		t.Fatal(err)
	}
	runner := &deleteRunner{}
	runner.candidates = []string{"codex-1", "orphan", "unbound"}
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
	runner.note = func(id string) { a.threads.SetArchived(seen, id) }
	if got := deletesAt(t, a, seen, seen); len(got)+len(runner.asked) != 0 {
		t.Fatalf("deleted %v, asked for %v", got, runner.asked)
	}
	if got := a.sweepSeatThreads(t.Context(), seen); !slices.Equal(got, []string{"orphan"}) {
		t.Fatalf("archived %v", got)
	}
	if ids, err := a.threads.Threads(); err != nil || len(ids) != 2 || !ids["codex-1"].Archived.IsZero() {
		t.Fatalf("recorded %+v (%v)", ids, err)
	}
}

// askSeat asks seat of n as a person does.
func askSeat(t *testing.T, n *node.Node, seat, body string) {
	t.Helper()
	chat, err := n.NewProjectChat(nil)
	if err == nil {
		_, err = n.SendRequest(node.SendRequest{ChatID: chat.ID, AuthorKind: node.AuthorHuman, AskSeats: []string{seat}, Body: body})
	}
	if err != nil {
		t.Fatal(err)
	}
}

// unusedSeat is a Codex seat whose turn is over.
func unusedSeat(t *testing.T, h *harness) (n *node.Node, seat string) {
	t.Helper()
	pid, seat := addCodexSeat(t, h)
	n = h.app.projects[pid].n
	eventuallyApp(t, "the end of the seat's turn", func() bool { return n.Seats()[0].Status == node.SeatOffline })
	return n, seat
}

// A seat's thread is archived once the seat was not used for threadUnusedFor and
// nothing waits for it, and deleted threadArchivedFor later; the seat stays, and
// its next message in between takes the thread back.
func TestDeleteThreadOfUnusedSeat(t *testing.T) {
	h, runner := deleteHarness(t)
	n, seat := unusedSeat(t, h)
	runner.candidates = []string{"codex-1"}
	sweep := func(at time.Time) []string {
		t.Helper()
		runner.note = func(id string) { h.app.threads.SetArchived(at, id) }
		return h.app.sweepSeatThreads(t.Context(), at)
	}
	now := time.Now()
	if got := sweep(now.Add(threadUnusedFor - time.Hour)); len(got) != 0 {
		t.Fatalf("archived %v too early", got)
	}
	unused := now.Add(threadUnusedFor + time.Hour)
	if _, err := n.StopSeat(seat); err != nil {
		t.Fatal(err)
	}
	askSeat(t, n, seat, "ещё")
	if got := sweep(unused); len(got) != 0 {
		t.Fatalf("archived %v with a message that waits", got)
	}
	if _, err := n.StartSeat(seat, false); err != nil {
		t.Fatal(err)
	}
	answered := func() {
		t.Helper()
		eventuallyApp(t, "the answer", func() bool { s := n.Seats()[0]; return len(s.Pending) == 0 && s.Status == node.SeatOffline })
	}
	answered()
	unused = unused.Add(time.Hour)
	if got := sweep(unused); !slices.Equal(got, []string{"codex-1"}) || n.Seats()[0].SessionID != "codex-1" {
		t.Fatalf("archived %v, seats %+v", got, n.Seats())
	}
	dead := unused.Add(threadArchivedFor)
	askSeat(t, n, seat, "и ещё")
	answered()
	if got := deletesAt(t, h.app, unused, dead); len(got)+len(runner.asked) != 0 {
		t.Fatalf("deleted %v, which the seat took back", got)
	}
	if got := sweep(unused); len(got) != 1 {
		t.Fatalf("archived %v", got)
	}
	// A message that comes while Codex looks at the thread keeps it.
	if _, err := n.StopSeat(seat); err != nil {
		t.Fatal(err)
	}
	runner.during = func() { askSeat(t, n, seat, "стойте") }
	if got := deletesAt(t, h.app, dead, dead); len(got) != 0 || len(runner.asked) != 1 {
		t.Fatalf("deleted %v, asked for %v", got, runner.asked)
	}
	runner.during = nil
	if _, err := n.StartSeat(seat, false); err != nil {
		t.Fatal(err)
	}
	answered()
	sweep(unused)
	if got := deletesAt(t, h.app, dead, dead); !slices.Equal(got, []string{"codex-1"}) {
		t.Fatalf("deleted %v", got)
	}
	if s := n.Seats(); len(s) != 1 || s[0].SessionID != "" || !s[0].Dormant {
		t.Fatalf("seats %+v", s)
	}
}

// A question that comes while its seat's thread is being deleted waits for the
// end of that and is answered in a new thread, without an error; when the
// deletion fails it goes on in the old one.
func TestQuestionDuringDeletion(t *testing.T) {
	for _, fails := range []bool{false, true} {
		t.Run("fails="+strconv.FormatBool(fails), func(t *testing.T) {
			h, runner := deleteHarness(t)
			n, seat := unusedSeat(t, h)
			unused := time.Now().Add(threadUnusedFor + time.Hour)
			h.app.threads.SetArchived(unused, "codex-1")
			specs := func() []node.LaunchSpec {
				runner.mu.Lock()
				defer runner.mu.Unlock()
				return slices.Clone(runner.specs)
			}
			before := len(specs())
			runner.request = func() {
				askSeat(t, n, seat, "вопрос посреди удаления")
				eventuallyApp(t, "the seat's turn to begin", func() bool { return n.Seats()[0].Status == node.SeatRunning })
				time.Sleep(100 * time.Millisecond)
				if got := specs(); len(got) != before {
					t.Errorf("a turn ran in a thread that is being deleted: %+v", got[before:])
				}
				if fails {
					runner.fail = errors.New("no answer")
				}
			}
			at := unused.Add(threadArchivedFor)
			if got := deletesAt(t, h.app, unused, at); fails != (len(got) == 0) {
				t.Fatalf("deleted %v", got)
			}
			eventuallyApp(t, "the turn", func() bool { s := n.Seats()[0]; return len(s.Pending) == 0 && s.Status == node.SeatOffline })
			got, want := specs(), ""
			if fails {
				want = "codex-1"
			}
			if len(got) != before+1 || got[before].ResumeID != want || !strings.Contains(got[before].Prompt, "вопрос посреди удаления") || n.Seats()[0].Error != "" {
				t.Fatalf("turns %+v, seat %+v", got[before:], n.Seats()[0])
			}
			if ids, err := h.app.threads.Threads(); err != nil || !ids["codex-1"].Archived.IsZero() {
				t.Fatalf("recorded %+v (%v)", ids, err)
			}
		})
	}
}

// Nothing is deleted while a context does not run or the record cannot be read or
// saved, nor a thread that a session joins with now or joined with before; an old
// Codex ends the run, and one run looks at a few threads only.
func TestDeleteGuards(t *testing.T) {
	h, runner := deleteHarness(t)
	pid, seat := addCodexSeat(t, h)
	if err := h.app.projects[pid].n.RemoveSeat(seat); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	later := now.Add(threadArchivedFor + time.Hour)
	h.app.threads.SetArchived(now, "codex-1")
	none := func(what string, asked int) {
		t.Helper()
		if got := deletesAt(t, h.app, later, later); len(got) != 0 || len(runner.asked) != asked {
			t.Fatalf("%s: deleted %v, asked for %v", what, got, runner.asked)
		}
		runner.asked = nil
	}
	ticks(h.app, now, later)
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
	none("a session joins with it", 0)
	release()

	good := h.app.threads
	h.app.threads = node.OpenThreadRecord(t.TempDir(), h.app.log)
	none("an unreadable record", 0)

	runner.fail = node.ErrCodexOld
	ids := []string{"1", "2", "3", "4", "5", "6", "7"}
	path := filepath.Join(t.TempDir(), "data", "many.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(jsonOf(t, ids)), 0o600); err != nil {
		t.Fatal(err)
	}
	many := node.OpenThreadRecord(path, h.app.log)
	ticks(h.app, now, later)
	h.app.threads = many
	for _, id := range ids {
		many.SetArchived(now, id)
	}
	ticks(h.app, now, later)
	for _, id := range ids {
		many.SetArchived(now, id)
	}
	none("an old Codex", 1)
	runner.fail = nil
	// The record's folder is gone: what a run notes is not on disk.
	if err := errors.Join(os.RemoveAll(filepath.Dir(path)), os.WriteFile(filepath.Dir(path), nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	none("a record that cannot be saved", 0)
	if err := os.Remove(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
	if got := deletesAt(t, h.app, later, later); len(got) != threadDeletes {
		t.Fatalf("one run deleted %v", got)
	}
	h.app.threads = good

	me := map[string]any{"session_id": "codex-1", "source": "codex", "folder": repoDir(t)}
	runner.asked = nil
	joinAs(t, h, me)
	none("a joined session's", 0)
	if code, raw := h.do(t, http.MethodPost, "/leave", jsonOf(t, me), nil); code != http.StatusOK {
		t.Fatalf("leave: %d %s", code, raw)
	}
	ticks(h.app, later, later.Add(100*day))
	later = later.Add(100 * day)
	none("its person left", 0)
}

// A thread two seats had counts from the removal of the last of them, also when
// no sweep ran in between.
func TestDeleteCountsFromLastSeat(t *testing.T) {
	h, runner := deleteHarness(t)
	runner.candidates = []string{"codex-1"}
	one, seatOne := addCodexSeat(t, h)
	two, seatTwo := addCodexSeat(t, h) // the runner's thread is codex-1 in every project
	eventuallyApp(t, "the second seat's thread", func() bool { return slices.Contains(h.app.projects[two].n.SeatSessions(), "codex-1") })
	if err := h.app.projects[one].n.RemoveSeat(seatOne); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	last := now.Add(8 * day)
	if err := h.app.projects[two].n.RemoveSeat(seatTwo); err != nil {
		t.Fatal(err)
	}
	runner.note = func(id string) { h.app.threads.SetArchived(last, id) }
	ticks(h.app, now, last)
	h.app.sweepSeatThreads(t.Context(), last)
	if got := deletesAt(t, h.app, last, last); len(got)+len(runner.asked) != 0 {
		t.Fatalf("deleted %v at once", got)
	}
	if got := deletesAt(t, h.app, last, last.Add(threadArchivedFor)); len(got) != 1 {
		t.Fatalf("deleted %v", got)
	}
}
