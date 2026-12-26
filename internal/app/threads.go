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

// The sweep of orphan Codex threads. A seat's Codex thread is archived when
// its seat leaves (node.RemoveSeat, node.Leave); threads of seats closed
// before that, or left behind when a seat's thread could not be resumed and a
// new one took its place, stay in the Codex app's sidebar. A while after
// start and then every threadSweepEvery, the app archives the threads
// it opened for seats itself (node.ThreadRecord: another instance's threads in
// the same CODEX_HOME look the same) that no seat of any of its running
// contexts resumes and that were idle for threadSweepIdle. It
// runs only while every binding's context runs (a seat of one that does not
// would look orphaned); a thread archived anyway is unarchived when its seat
// resumes it (node.CodexTurn).
//
// The same run then deletes, for good, a few recorded threads nobody will
// return to (deleteDeadThreads): their seat is gone for threadGoneFor, or it is
// still there and was not used for threadUnusedFor, and gets a new thread with
// its next message. Neither touches a thread a person used
// (node/launch_codex_delete.go).

const (
	threadSweepDelay = 2 * time.Minute
	threadSweepEvery = 6 * time.Hour
	threadSweepIdle  = time.Hour

	threadGoneFor   = 7 * 24 * time.Hour
	threadUnusedFor = 30 * 24 * time.Hour
	// threadDeletes bounds the threads one run looks at to delete them. They come
	// in no order, so ones that stay do not keep the others from their turn.
	threadDeletes = 5
)

// orphanArchiver archives the seats' threads no seat keeps
// (node.DesktopLauncher).
type orphanArchiver interface {
	ArchiveOrphanSessions(ctx context.Context, keep func(id string) bool, before time.Time, claim node.ArchiveClaim) ([]string, error)
}

// threadDeleter deletes a seat's thread that agent-link alone used and nothing
// happened in since before (node.DesktopLauncher).
type threadDeleter interface {
	DeleteSession(ctx context.Context, id string, before time.Time, claim node.ArchiveClaim, still func() bool) (bool, error)
}

// threadSweepLoop sweeps orphan seat threads threadSweepDelay after start and
// every threadSweepEvery, until ctx ends.
func (a *App) threadSweepLoop(ctx context.Context) {
	if _, ok := a.Launcher.(orphanArchiver); !ok {
		return
	}
	t := time.NewTimer(threadSweepDelay)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		a.sweepSeatThreads(ctx, time.Now())
		a.deleteDeadThreads(ctx, time.Now())
		t.Reset(threadSweepEvery)
	}
}

// sweepSeatThreads archives the orphan seat threads idle since before now
// minus threadSweepIdle; it returns the archived ones.
func (a *App) sweepSeatThreads(ctx context.Context, now time.Time) []string {
	oa, ok := a.Launcher.(orphanArchiver)
	if !ok {
		return nil
	}
	orphans, err := a.threads.Threads()
	if err != nil {
		a.log.Warn("orphan seat threads: not swept, their record is unreadable", "err", err)
		return nil
	}
	keep, ok := a.seatSessions()
	if !ok {
		a.log.Info("orphan seat threads: not swept while a context does not run")
		return nil
	}
	maps.DeleteFunc(orphans, func(id string, _ node.ThreadEntry) bool { return keep[id] })
	a.threads.SetGone(time.Time{}, slices.Collect(maps.Keys(keep))...)
	a.threads.SetGone(now, slices.Collect(maps.Keys(orphans))...)
	maps.DeleteFunc(orphans, func(_ string, e node.ThreadEntry) bool { return e.Archived })
	if len(orphans) == 0 {
		return nil
	}
	archived, err := oa.ArchiveOrphanSessions(ctx, func(id string) bool {
		_, orphan := orphans[id]
		return !orphan || a.seated(id)
	}, now.Add(-threadSweepIdle), a.claimArchive)
	a.threads.SetArchived(archived...)
	switch {
	case errors.Is(err, node.ErrNoAgent):
	case err != nil:
		a.log.Warn("archive orphan seat threads", "archived", len(archived), "err", err)
	case len(archived) > 0:
		a.log.Info("archived orphan seat threads", "threads", len(archived))
	}
	return archived
}

// deleteDeadThreads deletes up to threadDeletes recorded threads that are dead
// (deadThread) and returns them. One it cannot be sure of stays for a later run.
func (a *App) deleteDeadThreads(ctx context.Context, now time.Time) []string {
	del, ok := a.Launcher.(threadDeleter)
	if !ok {
		return nil
	}
	threads, err := a.threads.Threads()
	if err != nil {
		return nil // sweepSeatThreads said so
	}
	var deleted []string
	tried := 0
	for id := range threads {
		before, dead := a.deadThread(id, now)
		if !dead {
			continue
		}
		if tried++; tried > threadDeletes {
			break
		}
		still := func() bool {
			_, dead := a.deadThread(id, now)
			return dead
		}
		gone, err := del.DeleteSession(ctx, id, before, func(id string) (func(), bool) {
			free, _ := a.claims.try(id)
			if free != nil && !still() {
				free()
				free = nil
			}
			return free, free != nil
		}, still)
		switch {
		case errors.Is(err, node.ErrNoAgent), errors.Is(err, node.ErrCodexOld):
			return deleted
		case err != nil:
			a.log.Info("a dead seat thread is not deleted", "thread", id, "why", err)
		case gone:
			for _, c := range a.contexts() {
				c.n.ForgetThread(id)
			}
			a.threads.Drop(id)
			deleted = append(deleted, id)
			a.log.Info("deleted a dead seat thread", "thread", id)
		}
	}
	return deleted
}

// deadThread reports whether nobody will return to the recorded thread id, by
// what this app knows, and since when nothing may have happened in it.
func (a *App) deadThread(id string, now time.Time) (before time.Time, dead bool) {
	threads, err := a.threads.Threads()
	e, own := threads[id]
	running := a.contexts()
	if _, ok := a.seatSessions(); err != nil || !own || !ok {
		return time.Time{}, false
	}
	seated := false
	for _, c := range running {
		seat, busy, last := c.n.ThreadUse(id, now)
		if busy || seat && !last.Before(now.Add(-threadUnusedFor)) {
			return time.Time{}, false
		}
		seated = seated || seat
	}
	if seated {
		return now.Add(-threadUnusedFor), true
	}
	before = now.Add(-threadGoneFor)
	return before, !e.Gone.IsZero() && e.Gone.Before(before)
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

// threadClaims are the sessions that join or are archived right now, one
// holder each: of the two exactly one happens, and sees what the other did.
// It is no lock: only the same session waits, and only a join does.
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

// claimArchive is the node.ArchiveClaim of every archival of this app. A thread
// a session joins with now is refused: should the join fail, the sweep takes it.
// So is one no longer on record: a person joined with it, and it stays theirs
// after they leave.
func (a *App) claimArchive(id string) (release func(), ok bool) {
	free, _ := a.claims.try(id)
	if free == nil {
		return nil, false
	}
	threads, err := a.threads.Threads()
	if _, own := threads[id]; err != nil || !own || a.seated(id) {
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
	for {
		var freed <-chan struct{}
		if release, freed = a.claims.try(sid); release != nil {
			break
		}
		select {
		case <-freed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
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
