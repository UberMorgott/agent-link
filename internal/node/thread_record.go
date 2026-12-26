package node

import (
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

// ThreadRecord is the durable set of Codex threads this app opened for its
// seats, shared by the nodes of one app (SetThreadRecord). Several apps with
// their own data can share one CODEX_HOME, and nothing in a thread tells whose
// it is: the orphan sweep archives only threads recorded here. Threads left
// behind before the record existed are in no record and stay unswept.
//
// A thread leaves the record once agent-link archived it (Drop).
// shortcut: a thread a person archived or deleted by hand while no seat kept
// it stays here, one id each; prune against thread/list if the file ever gets big.
type ThreadRecord struct {
	path string
	log  *slog.Logger

	mu  sync.Mutex
	ids map[string]bool
	err error // the record could not be read: it is neither changed nor used
}

// OpenThreadRecord reads the record at path. A corrupt one is moved aside and
// starts empty; an unreadable one stays as it is and is not used (IDs).
func OpenThreadRecord(path string, log *slog.Logger) *ThreadRecord {
	r := &ThreadRecord{path: path, log: log, ids: map[string]bool{}}
	var ids, bad []string
	ok, err := readRecord(path, &ids, &bad)
	switch {
	case ok:
		for _, id := range ids {
			r.ids[id] = true
		}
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

// IDs is a copy of the recorded threads; an error when the record is unreadable.
func (r *ThreadRecord) IDs() (map[string]bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return maps.Clone(r.ids), r.err
}

// Drop forgets threads ids. A nil record (a node without an app) does nothing.
func (r *ThreadRecord) Drop(ids ...string) { r.set(false, ids) }

// set adds or drops ids and saves a change; a failed save is logged and what
// is in memory reaches the disk with the next one.
func (r *ThreadRecord) set(in bool, ids []string) {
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
		if r.ids[id] == in {
			continue
		}
		changed = true
		if in {
			r.ids[id] = true
		} else {
			delete(r.ids, id)
		}
	}
	if !changed {
		return
	}
	err := os.MkdirAll(filepath.Dir(r.path), 0o700)
	if err == nil {
		err = writeJSON(r.path, slices.Sorted(maps.Keys(r.ids)))
	}
	if err != nil {
		r.log.Warn("save the record of the seats' Codex threads", "err", err)
	}
}

// SetThreadRecord makes r the record of the threads of the node's seats; the
// ones its seats have already (seats.json) enter it now.
func (n *Node) SetThreadRecord(r *ThreadRecord) {
	n.threads = r
	n.recordThreads(n.seatList()...)
}

// recordThreads records the Codex threads of seats; a joined seat's is the
// person's own and never enters the record.
func (n *Node) recordThreads(seats ...Seat) {
	var ids []string
	for _, s := range seats {
		if s.Provider == ProviderCodex && s.SessionID != "" && !s.Joined {
			ids = append(ids, s.SessionID)
		}
	}
	n.threads.set(true, ids)
}
