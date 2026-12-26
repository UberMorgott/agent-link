package node

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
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
// An archived thread stays recorded until it is deleted (Drop). One a person
// used is theirs for good (Disown): its id stays in the file, so that a seat
// that still has it does not bring it back, and nothing else sees it.
type ThreadRecord struct {
	path string
	log  *slog.Logger

	mu      sync.Mutex
	entries threadEntries
	err     error // the record could not be read: it is neither changed nor used
}

// ThreadEntry is what the record keeps of a thread.
type ThreadEntry struct {
	// Turns are the turns agent-link started in the thread. Before is when they
	// began to be recorded: whose an earlier turn is only its prompt tells
	// (seatPrompt). Zero: recorded since the thread's first turn.
	Turns  []string  `json:"turns,omitempty"`
	Before time.Time `json:"before,omitzero"`
	// Gone is when the thread was first known to be without a seat.
	Gone time.Time `json:"gone,omitzero"`
	// Archived: agent-link archived it.
	Archived bool `json:"archived,omitempty"`
	// Theirs: a person used it.
	Theirs bool `json:"theirs,omitempty"`
}

type threadEntries map[string]ThreadEntry

// UnmarshalJSON also reads the list of ids that versions up to 0.6.88 wrote.
func (m *threadEntries) UnmarshalJSON(b []byte) error {
	var ids []string
	if json.Unmarshal(b, &ids) != nil {
		return json.Unmarshal(b, (*map[string]ThreadEntry)(m))
	}
	now := time.Now().UTC()
	*m = threadEntries{}
	for _, id := range ids {
		(*m)[id] = ThreadEntry{Before: now}
	}
	return nil
}

// OpenThreadRecord reads the record at path. A corrupt one is moved aside and
// starts empty; an unreadable one stays as it is and is not used (Threads).
func OpenThreadRecord(path string, log *slog.Logger) *ThreadRecord {
	r := &ThreadRecord{path: path, log: log}
	var bad []string
	ok, err := readRecord(path, &r.entries, &bad)
	if !ok || r.entries == nil {
		r.entries = threadEntries{}
	}
	switch {
	case ok:
		r.saveLocked() // Before of an old list must not move with every start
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

// Threads is a copy of the recorded threads, without the ones that are a
// person's; an error when the record is unreadable.
func (r *ThreadRecord) Threads() (map[string]ThreadEntry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]ThreadEntry{}
	for id, e := range r.entries {
		if !e.Theirs {
			out[id] = e
		}
	}
	return out, r.err
}

// Drop forgets threads ids: they are deleted.
func (r *ThreadRecord) Drop(ids ...string) {
	r.update(ids, func(ThreadEntry, bool) (ThreadEntry, bool) { return ThreadEntry{}, false })
}

// Disown leaves threads ids to the person who used them.
func (r *ThreadRecord) Disown(ids ...string) {
	r.update(ids, func(_ ThreadEntry, known bool) (ThreadEntry, bool) { return ThreadEntry{Theirs: true}, known })
}

// SetArchived notes that agent-link archived threads ids.
func (r *ThreadRecord) SetArchived(ids ...string) {
	r.update(ids, func(e ThreadEntry, known bool) (ThreadEntry, bool) {
		e.Archived = true
		return e, known
	})
}

// SetGone notes that no seat has threads ids since now, or since an earlier
// note of it; a zero now that one has them.
func (r *ThreadRecord) SetGone(now time.Time, ids ...string) {
	r.update(ids, func(e ThreadEntry, known bool) (ThreadEntry, bool) {
		if now.IsZero() || e.Gone.IsZero() {
			e.Gone = now.UTC()
		}
		return e, known
	})
}

// setSeated records threads ids of seats; the turns a new one had by before are
// not on record.
func (r *ThreadRecord) setSeated(before time.Time, ids ...string) {
	r.update(ids, func(e ThreadEntry, known bool) (ThreadEntry, bool) {
		if !known {
			e.Before = before
		}
		e.Gone, e.Archived = time.Time{}, false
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
	r.update([]string{id}, func(e ThreadEntry, _ bool) (ThreadEntry, bool) {
		e.Turns = append(slices.Clip(e.Turns), turn)
		return e, true
	})
}

// update puts what f makes of the entry of each of ids in its place, or takes
// it out, and saves a change; a failed save is logged and what is in memory
// reaches the disk with the next one. A person's thread stays theirs. A nil
// record (a node without an app) does nothing.
func (r *ThreadRecord) update(ids []string, f func(e ThreadEntry, known bool) (ThreadEntry, bool)) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return
	}
	changed := false
	for _, id := range ids {
		old, known := r.entries[id]
		if old.Theirs {
			continue
		}
		e, keep := f(old, known)
		if keep == known && (!keep || reflect.DeepEqual(e, old)) {
			continue
		}
		changed = true
		if keep {
			r.entries[id] = e
		} else {
			delete(r.entries, id)
		}
	}
	if changed {
		r.saveLocked()
	}
}

func (r *ThreadRecord) saveLocked() {
	err := os.MkdirAll(filepath.Dir(r.path), 0o700)
	if err == nil {
		err = writeJSON(r.path, r.entries)
	}
	if err != nil {
		r.log.Warn("save the record of the seats' Codex threads", "err", err)
	}
}

// SetThreadRecord makes r the record of the threads of the node's seats; the
// ones its seats have already (seats.json) enter it now.
func (n *Node) SetThreadRecord(r *ThreadRecord) {
	n.threads = r
	r.setSeated(time.Now().UTC(), seatThreads(n.seatList()...)...)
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
