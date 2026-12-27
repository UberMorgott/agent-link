package node

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"time"
)

// ThreadRecord is the durable set of Codex threads this app opened for its
// seats, shared by the nodes of one app (SetThreadRecord). Several apps with
// their own data can share one CODEX_HOME, and nothing in a thread tells whose
// it is: only threads recorded here are archived or deleted. Threads left
// behind before the record existed are in no record and stay.
//
// Nothing is archived or deleted by a record that is not on disk as it is in
// memory (Threads).
type ThreadRecord struct {
	path string
	log  *slog.Logger

	mu     sync.Mutex
	f      threadFile
	sample time.Time // last Tick including the process monotonic reading, never persisted
	dirty  bool      // the last save failed
	err    error     // the record could not be read: it is neither changed nor used
}

// ThreadEntry is what the record keeps of a thread.
type ThreadEntry struct {
	// Turns are the turns agent-link started in the thread.
	Turns []string `json:"turns,omitempty"`
	// Archived is when agent-link archived it, which nobody took back; zero:
	// agent-link did not archive it, or it is in use again. A use after it is a
	// person's, so it never moves. Counted is since when the days to its deletion
	// count (Tick).
	Archived time.Time `json:"archived,omitzero"`
	Counted  time.Time `json:"counted,omitzero"`
	// Keep: it can never be told that agent-link alone used it, so it is never
	// deleted.
	Keep bool `json:"keep,omitempty"`
	// Theirs: a person used it, or a seat nobody knows of may have it. It is
	// never archived or deleted, and stays here so that no seat brings it back.
	Theirs bool `json:"theirs,omitempty"`
}

type threadFile struct {
	Threads map[string]ThreadEntry `json:"threads"`
	// Swept is the last look for threads to delete (Tick).
	Swept time.Time `json:"swept,omitzero"`
	// Steady is the last look at which the clock could not be trusted (Tick).
	Steady time.Time `json:"steady,omitzero"`
	// Lost are the seats files moved aside as corrupt, by their time, whose
	// threads were left alone (lostSeats).
	Lost map[string]time.Time `json:"lost,omitempty"`
	// Seats are the seats files seen: one that is no more is lost too.
	Seats map[string]bool `json:"seats,omitempty"`
}

// UnmarshalJSON also reads the list of ids that versions up to 0.6.88 wrote.
func (f *threadFile) UnmarshalJSON(b []byte) error {
	var ids []string
	if json.Unmarshal(b, &ids) != nil {
		type plain threadFile
		return json.Unmarshal(b, (*plain)(f))
	}
	f.Threads = map[string]ThreadEntry{}
	for _, id := range ids {
		f.Threads[id] = ThreadEntry{}
	}
	return nil
}

// OpenThreadRecord reads the record at path. A corrupt one is moved aside and
// starts empty; an unreadable one stays as it is and is not used (Threads).
func OpenThreadRecord(path string, log *slog.Logger) *ThreadRecord {
	r := &ThreadRecord{path: path, log: log}
	var bad []string
	ok, err := readRecord(path, &r.f, &bad)
	if !ok {
		r.f = threadFile{}
	}
	if r.f.Threads == nil {
		r.f.Threads = map[string]ThreadEntry{}
	}
	switch {
	case ok:
	case errors.Is(err, fs.ErrNotExist):
		log.Info("no record of the seats' Codex threads yet: earlier orphans are not swept", "file", path)
	case err != nil:
		r.err = err
		log.Error("seats' Codex threads are not recorded or swept: the record is unreadable", "file", path, "err", err)
	default:
		log.Error("corrupt record of the seats' Codex threads moved aside: earlier orphans are not swept", "file", path+".bad")
	}
	return r
}

// Threads is a copy of the recorded threads, without the ones to leave alone; an
// error when the record is unreadable or cannot be saved.
func (r *ThreadRecord) Threads() (map[string]ThreadEntry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := maps.Clone(r.f.Threads)
	maps.DeleteFunc(out, func(_ string, e ThreadEntry) bool { return e.Theirs })
	return out, r.saveLocked()
}

// Drop forgets thread id: it is deleted.
func (r *ThreadRecord) Drop(id string) {
	_ = r.update([]string{id}, func(ThreadEntry, bool) (ThreadEntry, bool) { return ThreadEntry{}, false })
}

// Disown leaves the recorded ones of threads ids to the person who used them; an
// error when that is not on disk.
func (r *ThreadRecord) Disown(ids ...string) error {
	return r.update(ids, func(_ ThreadEntry, known bool) (ThreadEntry, bool) { return ThreadEntry{Theirs: true}, known })
}

// SetArchived notes that agent-link archived thread id at now.
func (r *ThreadRecord) SetArchived(now time.Time, id string) {
	_ = r.update([]string{id}, func(e ThreadEntry, known bool) (ThreadEntry, bool) {
		e.Archived, e.Counted = wallTime(now), wallTime(now)
		return e, known
	})
}

// setKeep notes that thread id can never be told to be agent-link's alone.
func (r *ThreadRecord) setKeep(id string) {
	_ = r.update([]string{id}, func(e ThreadEntry, known bool) (ThreadEntry, bool) {
		e.Keep = true
		return e, known
	})
}

// setSeated records threads ids, which seats have or go on with.
func (r *ThreadRecord) setSeated(ids ...string) {
	_ = r.update(ids, func(e ThreadEntry, _ bool) (ThreadEntry, bool) {
		e.Archived, e.Counted = time.Time{}, time.Time{}
		return e, true
	})
}

// addTurn records turn, which agent-link started in thread id.
// shortcut: every turn rewrites the file with all of them, some 40 bytes each;
// append to a log if a seat ever gets to tens of thousands.
func (r *ThreadRecord) addTurn(id, turn string) {
	if turn == "" {
		return
	}
	_ = r.update([]string{id}, func(e ThreadEntry, _ bool) (ThreadEntry, bool) {
		e.Turns = append(slices.Clip(e.Turns), turn)
		return e, true
	})
}

// update puts what f makes of the entry of each of ids in its place, or takes
// it out, and saves. A failed save is logged, returned, and tried again with the
// next use. A thread to leave alone stays so. A nil record (a node without an
// app) does nothing.
func (r *ThreadRecord) update(ids []string, f func(e ThreadEntry, known bool) (ThreadEntry, bool)) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range ids {
		old, known := r.f.Threads[id]
		if old.Theirs || r.err != nil {
			continue
		}
		e, keep := f(old, known)
		if keep == known && (!keep || reflect.DeepEqual(e, old)) {
			continue
		}
		r.dirty = true
		if keep {
			r.f.Threads[id] = e
		} else {
			delete(r.f.Threads, id)
		}
	}
	return r.saveLocked()
}

// saveLocked writes what is not on disk yet.
func (r *ThreadRecord) saveLocked() error {
	if r.err != nil || !r.dirty {
		return r.err
	}
	err := os.MkdirAll(filepath.Dir(r.path), 0o700)
	if err == nil {
		err = writeJSON(r.path, r.f)
	}
	if err != nil {
		r.log.Warn("save the record of the seats' Codex threads", "err", err)
	}
	r.dirty = err != nil
	return err
}

// wallTime is t as the clock shows it: a difference of two shows a jump of the
// clock, which the monotonic reading of time.Now hides.
func wallTime(t time.Time) time.Time { return t.Round(0).UTC() }

// maxSweepGap is the longest time between two sweeps in which the clock, or an
// app that did not run, is not suspected.
const maxSweepGap = 24 * time.Hour

// clockOK compares wall time with elapsed time in this process. Without
// both monotonic readings, only a sweep can renew the one-hour trust window.
func (r *ThreadRecord) clockOK(now time.Time, sweeping bool) bool {
	gap := wallTime(now).Sub(r.f.Swept)
	if gap < 0 || gap > maxSweepGap {
		return false
	}
	if now == now.Round(0) || r.sample == r.sample.Round(0) { //nolint:staticcheck // QF1009: == sees the missing monotonic reading, Equal does not
		return sweeping || gap < time.Hour
	}
	return (gap - now.Sub(r.sample)).Abs() < time.Minute
}

// Tick notes that threads to delete are looked for at now. It reports false, and
// nothing may be deleted, when the clock cannot be trusted since the last time:
// the days of every archived thread then count from now. One archived by a clock
// ahead of now is kept: a use since cannot be told from one before.
func (r *ThreadRecord) Tick(now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return false
	}
	jump := !r.clockOK(now, true)
	r.sample = now
	now = wallTime(now)
	for _, e := range r.f.Threads {
		jump = jump || !e.Keep && (e.Archived.After(now) || e.Counted.After(now)) // a kept one was dealt with
	}
	for id, e := range r.f.Threads {
		if jump && !e.Archived.IsZero() {
			e.Counted, e.Keep = now, e.Keep || e.Archived.After(now)
			r.f.Threads[id] = e
		}
	}
	if jump {
		r.f.Steady = now
	}
	r.f.Swept, r.dirty = now, true
	return r.saveLocked() == nil && !jump
}

// Steady is since when the clock can be trusted by every Tick (zero: none found
// a jump), which days to a deletion count from at the earliest. ok is false, and
// nothing may be deleted, unless the clock still agrees with the last Tick.
func (r *ThreadRecord) Steady(now time.Time) (since time.Time, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.f.Steady, r.err == nil && !r.dirty && r.clockOK(now, false)
}

// lostSeats leaves every thread on record alone for good, once for each corrupt
// seats file moved aside to path at: any of them may be of a seat nobody knows.
func (r *ThreadRecord) lostSeats(path string, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil || r.f.Lost[path].Equal(at) && !at.IsZero() {
		return
	}
	for id := range r.f.Threads {
		r.f.Threads[id] = ThreadEntry{Theirs: true}
	}
	if r.f.Lost == nil {
		r.f.Lost = map[string]time.Time{}
	}
	r.f.Lost[path], r.dirty = at, true
	r.log.Warn("a seats file was corrupt or vanished: the Codex threads on record are never archived or deleted", "file", path, "threads", len(r.f.Threads))
	_ = r.saveLocked()
}

// setSeats notes that the seats file path exists, or that its loss is dealt with.
func (r *ThreadRecord) setSeats(path string, exists bool) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil || r.f.Seats[path] == exists {
		return
	}
	if r.f.Seats == nil {
		r.f.Seats = map[string]bool{}
	}
	if r.f.Seats[path], r.dirty = true, true; !exists {
		delete(r.f.Seats, path)
	}
	_ = r.saveLocked()
}

func (r *ThreadRecord) sawSeats(path string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.f.Seats[path]
}

// checkLost calls lostSeats when the seats file of data folder dir vanished, or a
// corrupt one was moved aside there, by this start or an earlier one.
func (r *ThreadRecord) checkLost(dir string) {
	path := filepath.Join(dir, "seats.json")
	if _, err := os.Stat(path); err == nil {
		r.setSeats(path, true)
	} else if errors.Is(err, fs.ErrNotExist) && r.sawSeats(path) {
		r.lostSeats(path, time.Time{})
		r.setSeats(path, false) // last: cut off before it, the next start does this again
	}
	path += ".bad"
	st, err := os.Stat(path)
	switch {
	case err == nil:
		r.lostSeats(path, wallTime(st.ModTime()))
	case !errors.Is(err, fs.ErrNotExist):
		r.lostSeats(path, time.Time{})
	}
}

// KeepStored leaves alone the threads of the seats stored in data folder dir of
// a project that no binding names: it comes back with its binding.
func (r *ThreadRecord) KeepStored(dir string) {
	r.checkLost(dir)
	var seats []Seat
	path := filepath.Join(dir, "seats.json")
	if err := readJSON(path, &seats); err != nil && !errors.Is(err, fs.ErrNotExist) {
		r.lostSeats(path, time.Time{})
	}
	_ = r.Disown(seatThreads(seats...)...)
}

// SetThreadRecord makes r the record of the threads of the node's seats; the
// ones its seats have already (seats.json) enter it now, and the ones of joined
// sessions are their persons'.
func (n *Node) SetThreadRecord(r *ThreadRecord) {
	n.threads = r
	r.checkLost(filepath.Dir(n.seats.path))
	seats := n.seatList()
	_ = r.update(seatThreads(seats...), func(e ThreadEntry, _ bool) (ThreadEntry, bool) { return e, true })
	for _, s := range seats {
		if s.Joined {
			_ = r.Disown(s.SessionID)
		}
	}
}

// seatThreads are the Codex threads of seats that agent-link opened; a joined
// seat's is the person's own.
func seatThreads(seats ...Seat) []string {
	var ids []string
	for _, s := range seats {
		if s.Provider == ProviderCodex && s.SessionID != "" && !s.Joined {
			ids = append(ids, s.SessionID)
		}
	}
	return ids
}

// ThreadUse is how this node uses session sid at now: whether a seat has it and
// when agent-link last ran that seat, and whether anything runs, waits or is
// held for it, or a person has it open or joined with it.
func (n *Node) ThreadUse(sid string, now time.Time) (seat, busy bool, last time.Time) {
	busy = n.sess.liveIDs(now)[sid] || n.waits.waiting(sid)
	st := n.seats
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, s := range st.seats {
		if s.SessionID != sid {
			continue
		}
		seat = true
		busy = busy || s.Joined || len(s.Pending) > 0 || st.run[s.ID] != nil || st.deferred[s.ID]
		for _, t := range []time.Time{s.CreatedAt, s.LastTurn} {
			if t.After(last) {
				last = t
			}
		}
	}
	return seat, busy, last
}

// ForgetThread takes the deleted thread sid from its seat, which starts a new
// one with its next message.
func (n *Node) ForgetThread(sid string) {
	st := n.seats
	st.mu.Lock()
	changed := false
	for _, s := range st.seats {
		if s.SessionID == sid && !s.Joined {
			s.SessionID, s.Dormant, changed = "", true, true
		}
	}
	var err error
	if changed {
		err = st.saveLocked()
	}
	st.mu.Unlock()
	if err != nil {
		n.log.Warn("save seats", "err", err)
	}
	if changed {
		n.changed("seats")
	}
}
