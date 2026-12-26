package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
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

const (
	threadSweepDelay = 2 * time.Minute
	threadSweepEvery = 6 * time.Hour
	threadSweepIdle  = time.Hour
)

// orphanArchiver archives the seats' threads no seat keeps
// (node.DesktopLauncher).
type orphanArchiver interface {
	ArchiveOrphanSessions(ctx context.Context, keep func(id string) bool, before time.Time, claim node.ArchiveClaim) ([]string, error)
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
	orphans, err := a.threads.IDs()
	if err != nil {
		a.log.Warn("orphan seat threads: not swept, their record is unreadable", "err", err)
		return nil
	}
	keep, ok := a.seatSessions()
	if !ok {
		a.log.Info("orphan seat threads: not swept while a context does not run")
		return nil
	}
	maps.DeleteFunc(orphans, func(id string, _ bool) bool { return keep[id] })
	if len(orphans) == 0 {
		return nil
	}
	archived, err := oa.ArchiveOrphanSessions(ctx, func(id string) bool { return !orphans[id] || a.seated(id) }, now.Add(-threadSweepIdle), a.claimArchive)
	a.threads.Drop(archived...)
	switch {
	case errors.Is(err, node.ErrNoAgent):
	case err != nil:
		a.log.Warn("archive orphan seat threads", "archived", len(archived), "err", err)
	case len(archived) > 0:
		a.log.Info("archived orphan seat threads", "threads", len(archived))
	}
	return archived
}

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
	if own, err := a.threads.IDs(); err != nil || !own[id] || a.seated(id) {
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
