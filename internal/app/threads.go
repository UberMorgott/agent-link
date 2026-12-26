package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/UberMorgott/agent-link/internal/node"
)

// The Codex threads agent-link opened for seats (node.ThreadRecord: another
// instance's threads in the same CODEX_HOME look the same) go in two steps.
//
// They are archived first, which can be undone: when their seat leaves
// (node.RemoveSeat, node.Leave), and by a sweep a while after start and then every
// threadSweepEvery, which takes the ones that no seat of any running context has
// or whose seat was not used for threadUnusedFor, and that were idle for
// threadSweepIdle. It runs only while every binding's context runs (a seat of one
// that does not would look gone). The seat's next message brings its thread back
// (node.CodexTurn).
//
// The same run then deletes, for good, a few of the threads that agent-link
// archived threadArchivedFor ago and that nobody took back since
// (deleteDeadThreads). There is no other way to a deletion. Neither step touches a
// thread a person used (node/launch_codex_delete.go).

const (
	threadSweepDelay = 2 * time.Minute
	threadSweepEvery = 6 * time.Hour
	threadSweepIdle  = time.Hour

	threadUnusedFor   = 30 * 24 * time.Hour
	threadArchivedFor = 7 * 24 * time.Hour
	// threadDeletes bounds the threads one run looks at to delete them. They come
	// in no order, so ones that stay do not keep the others from their turn.
	threadDeletes = 5
)

// orphanArchiver archives the seats' threads that keep does not keep, and notes
// them on the record (node.DesktopLauncher).
type orphanArchiver interface {
	ArchiveOrphanSessions(ctx context.Context, keep func(id string) bool, before time.Time, claim node.ArchiveClaim) ([]string, error)
}

// threadDeleter deletes an archived thread that agent-link alone used
// (node.DesktopLauncher).
type threadDeleter interface {
	DeleteSession(ctx context.Context, id string, still func() bool) (bool, error)
}

// threadSweepLoop sweeps the seats' threads, and then the data of left projects
// (sweepLeft), threadSweepDelay after start and every threadSweepEvery, until
// ctx ends.
func (a *App) threadSweepLoop(ctx context.Context) {
	if _, ok := a.Launcher.(orphanArchiver); !ok {
		return
	}
	t := time.NewTimer(threadSweepDelay)
	defer t.Stop()
	var kept leftSweep
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		a.sweepSeatThreads(ctx, time.Now())
		a.deleteDeadThreads(ctx, time.Now)
		kept = a.logLeft(a.sweepLeft(ctx, time.Now), kept)
		t.Reset(threadSweepEvery)
	}
}

// sweepSeatThreads archives the seat threads that rest at now and were idle for
// threadSweepIdle; it returns the archived ones.
func (a *App) sweepSeatThreads(ctx context.Context, now time.Time) []string {
	oa, ok := a.Launcher.(orphanArchiver)
	if !ok {
		return nil
	}
	resting, err := a.threads.Threads()
	if err != nil {
		a.log.Warn("seat threads: not swept, their record cannot be read or saved", "err", err)
		return nil
	}
	if _, ok := a.seatSessions(); !ok {
		a.log.Info("seat threads: not swept while a context does not run")
		return nil
	}
	maps.DeleteFunc(resting, func(id string, e node.ThreadEntry) bool {
		rests, _ := a.threadRests(id, now)
		return !rests || !e.Archived.IsZero()
	})
	if len(resting) == 0 {
		return nil
	}
	archived, err := oa.ArchiveOrphanSessions(ctx, func(id string) bool {
		_, ok := resting[id]
		return !ok
	}, now.Add(-threadSweepIdle), func(id string) (func(), bool) { return a.claimResting(id, now) })
	switch {
	case errors.Is(err, node.ErrNoAgent):
	case err != nil:
		a.log.Warn("archive orphan seat threads", "archived", len(archived), "err", err)
	case len(archived) > 0:
		a.log.Info("archived orphan seat threads", "threads", len(archived))
	}
	return archived
}

// deleteDeadThreads deletes up to threadDeletes recorded threads that are dead by
// the clock now (deadThread) and returns them.
func (a *App) deleteDeadThreads(ctx context.Context, now func() time.Time) []string {
	del, ok := a.Launcher.(threadDeleter)
	if !ok {
		return nil
	}
	start := now().Round(0) // the clock's own time shows its jumps
	if !a.threads.Tick(start) {
		return nil
	}
	threads, err := a.threads.Threads()
	if err != nil {
		return nil // sweepSeatThreads said so
	}
	var deleted []string
	tried := 0
	for id := range threads {
		dead := func() bool {
			t := now().Round(0)
			return t.Sub(start).Abs() < time.Hour && a.deadThread(id, t)
		}
		if !dead() {
			continue
		}
		if tried++; tried > threadDeletes {
			break
		}
		gone, err := a.deleteThread(ctx, del, id, dead)
		switch {
		case errors.Is(err, node.ErrNoAgent), errors.Is(err, node.ErrCodexOld):
			return deleted
		case err != nil:
			a.log.Info("a dead seat thread is not deleted", "thread", id, "why", err)
		case gone:
			deleted = append(deleted, id)
			a.log.Info("deleted a dead seat thread", "thread", id)
		}
	}
	return deleted
}

// deleteThread deletes thread id while it is dead. It holds the thread until no
// seat has it any more: a turn of its seat waits for that (node.SetArchiveClaim)
// and starts a new thread.
func (a *App) deleteThread(ctx context.Context, del threadDeleter, id string, dead func() bool) (bool, error) {
	release, _ := a.claims.try(id)
	if release == nil {
		return false, nil
	}
	defer release()
	if !dead() {
		return false, nil
	}
	gone, err := del.DeleteSession(ctx, id, dead)
	if gone && err == nil {
		for _, c := range a.contexts() {
			c.n.ForgetThread(id)
		}
		a.threads.Drop(id)
	}
	return gone, err
}

// deadThread reports whether nobody will return to the recorded thread id, by
// what this app knows at now.
func (a *App) deadThread(id string, now time.Time) bool {
	threads, err := a.threads.Threads()
	e := threads[id]
	if err != nil || e.Keep || e.Archived.IsZero() || now.Sub(e.Counted) < threadArchivedFor {
		return false
	}
	rests, open := a.threadRests(id, now)
	return rests && !open
}

// threadRests reports whether no seat needs thread id: none has it, or one that
// was not used for threadUnusedFor by now and nothing runs, waits or is held for
// it. While a context does not run nobody can tell. open: a session has it or
// waits with it, whether of a seat or not.
func (a *App) threadRests(id string, now time.Time) (rests, open bool) {
	running := a.contexts()
	if _, ok := a.seatSessions(); !ok {
		return false, false
	}
	rests = true
	for _, c := range running {
		seat, busy, last := c.n.ThreadUse(id, now)
		open = open || busy
		if seat && (busy || !last.Before(now.Add(-threadUnusedFor))) {
			rests = false
		}
	}
	return rests, open
}

// contexts are the running contexts.
func (a *App) contexts() []*appContext {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := slices.Collect(maps.Values(a.projects))
	if a.legacy != nil {
		out = append(out, a.legacy)
	}
	return out
}

// SeatThreads is the record of the Codex threads the app opened for its seats.
func (a *App) SeatThreads() *node.ThreadRecord { return a.threads }

// seated reports whether a seat of any context has session id. While a context
// does not run nobody can tell: then every session counts, and the sweep takes
// the thread later.
func (a *App) seated(id string) bool {
	keep, ok := a.seatSessions()
	return !ok || keep[id]
}

// seatSessions are the sessions of the seats of every running context; false
// unless the app is configured and every binding's context runs.
func (a *App) seatSessions() (map[string]bool, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.configured {
		return nil, false
	}
	for _, b := range a.s.Bindings {
		if a.projects[b.ID] == nil {
			return nil, false
		}
	}
	keep := map[string]bool{}
	add := func(c *appContext) {
		for _, id := range c.n.SeatSessions() {
			keep[id] = true
		}
	}
	if a.legacy != nil {
		add(a.legacy)
	}
	for _, c := range a.projects {
		add(c)
	}
	return keep, true
}

// joinThreadWait bounds how long a join waits for an archival of its thread to
// end and for the thread to come back (App.takeThread).
const joinThreadWait = 15 * time.Second

// errThreadArchived: the thread of a joining session was archived and could not
// be brought back.
var errThreadArchived = errors.New("the session's thread is archived")

// threadUnarchiver brings a Codex thread back from the archive
// (node.DesktopLauncher).
type threadUnarchiver interface {
	UnarchiveSession(ctx context.Context, id string) error
}

// threadClaims are the sessions that join, are archived or deleted, or begin a
// seat's turn right now, one holder each: of these exactly one happens, and sees
// what the other did. It is no lock: only the same session waits, and only a join
// or a turn does.
type threadClaims struct {
	mu   sync.Mutex
	held map[string]chan struct{} // closed when its holder ends
	// archived: the threads whose archival was asked for since the start; a join
	// brings its own back.
	archived map[string]bool
}

// try takes id; when it is held, freed is closed once it no longer is.
func (c *threadClaims) try(id string) (release func(), freed <-chan struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ch := c.held[id]; ch != nil {
		return nil, ch
	}
	if c.held == nil {
		c.held, c.archived = map[string]chan struct{}{}, map[string]bool{}
	}
	ch := make(chan struct{})
	c.held[id] = ch
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.held, id)
		close(ch)
	}, nil
}

func (c *threadClaims) setArchived(id string, archived bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if archived {
		c.archived[id] = true
	} else {
		delete(c.archived, id)
	}
}

func (c *threadClaims) wasArchived(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.archived[id]
}

// wait takes id once its holder ends; an error when ctx ended first.
func (c *threadClaims) wait(ctx context.Context, id string) (release func(), err error) {
	for {
		release, freed := c.try(id)
		if release != nil {
			return release, nil
		}
		select {
		case <-freed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// claimArchive is the node.ArchiveClaim of the archival of a seat that left.
func (a *App) claimArchive(id string) (release func(), ok bool) {
	return a.claimResting(id, time.Now())
}

// claimResting takes thread id for its archival while it rests at now. A thread
// a session joins with now is refused: should the join fail, the sweep takes it.
// So is one no longer on record: a person joined with it, and it stays theirs
// after they leave.
func (a *App) claimResting(id string, now time.Time) (release func(), ok bool) {
	free, _ := a.claims.try(id)
	if free == nil {
		return nil, false
	}
	threads, err := a.threads.Threads()
	rests, _ := a.threadRests(id, now)
	if _, own := threads[id]; err != nil || !own || !rests {
		free()
		return nil, false
	}
	return func() {
		a.claims.setArchived(id, true) // failed or cut off too: nobody knows how far it came
		free()
	}, true
}

// takeThread takes session sid for its join, until release: it waits for an
// archival of the session's thread to end and brings the thread back. It fails
// with context.DeadlineExceeded while the archival still runs, or
// errThreadArchived. The caller holds no lock.
func (a *App) takeThread(ctx context.Context, sid string) (release func(), err error) {
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(a.joinWait, joinThreadWait))
	defer cancel()
	if release, err = a.claims.wait(ctx, sid); err != nil {
		return nil, err
	}
	if !a.claims.wasArchived(sid) {
		return release, nil
	}
	err = errors.ErrUnsupported
	if u, ok := a.Launcher.(threadUnarchiver); ok {
		err = u.UnarchiveSession(ctx, sid)
	}
	if err != nil {
		release()
		return nil, fmt.Errorf("%w: %w", errThreadArchived, err)
	}
	a.claims.setArchived(sid, false)
	return release, nil
}
