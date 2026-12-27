package node

import (
	"errors"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Delivery leases (docs/notes/delivery-lease.md). Every hand-off of an
// unread message to one owner (a session, a desktop launch, a seat's turn) is
// a lease with a deadline:
//
//	pending -> leased(owner, deadline) -> running -> acked
//	                  |                     |
//	                  +---- retry <---------+----> failed (needs_human)
//
// leased: the owner was handed the message (a claim, a wake post, a queued
// prompt, a launch). running: proof the owner's turn has it (its ack at the
// woken prompt, a launch's session id, LeaseStart). A lease that loses its
// owner (wake failed, session ended or gone, deadline passed without proof)
// goes back (retry) with a bounded backoff and the owner counts one failure;
// an owner that failed a message maxOwnerFails times is passed over for it
// (routeOf, wakeIdle, orphans). After maxLeaseAttempts automatic leases the
// message is failed: no automatic delivery any more, its author hears
// needs_human, and the hooks still deliver it at a session's next event.
//
// The book is persisted in leases.json: after a restart a message is not
// woken for again beyond its caps, and a lapsed wake's token still proves.
// Lock order: n.sess.claimMu, then leaseBook.mu.

// Lease states.
const (
	LeasePending = "pending"
	LeaseLeased  = "leased"
	LeaseRunning = "running"
	LeaseAcked   = "acked"
	LeaseRetry   = "retry"
	LeaseFailed  = "failed"
)

// Lease vias: how the owner was handed the message.
const (
	ViaHook   = "hook"   // a session's hook claimed it (the session is in a turn)
	ViaInbox  = "inbox"  // the node posted a wake to a Claude session's inbox
	ViaQueue  = "queue"  // the node queued a Codex wake
	ViaWaiter = "waiter" // a Claude session's background waiter woke it
	ViaLaunch = "launch" // a desktop launch's first turn
	ViaSeat   = "seat"   // the node's turn of a seat
)

// The lease book's file and record keeping (its budgets: policy.go).
const (
	leaseFile = "leases.json"
	// leaseDoneKeep: a record of a message no longer unread is kept this long
	// (the API shows it); leaseKeep bounds every record.
	leaseDoneKeep = 10 * time.Minute
	leaseKeep     = 7 * 24 * time.Hour
)

// Lease is one message's delivery lease for one recipient on this node.
type Lease struct {
	ID    string `json:"id"`             // message id
	Seat  string `json:"seat,omitempty"` // the seat it is pending for; "" for the node's sessions
	State string `json:"state"`
	Owner string `json:"owner,omitempty"`
	Via   string `json:"via,omitempty"`
	Token string `json:"token,omitempty"`
	// Attempts counts automatic leases (every via but ViaHook); WaiterWakes
	// the ViaWaiter ones (maxWaiterWakes), the last at WaiterAt.
	Attempts    int       `json:"attempts,omitempty"`
	WaiterWakes int       `json:"waiter_wakes,omitempty"`
	WaiterAt    time.Time `json:"waiter_at,omitzero"`
	// Fails counts failed leases per owner.
	Fails    map[string]int `json:"fails,omitempty"`
	Deadline time.Time      `json:"deadline,omitzero"`
	NextAt   time.Time      `json:"next_at,omitzero"`
	Reason   string         `json:"reason,omitempty"`
	// Hold: running with no deadline, its ack pending (holdForAck).
	Hold bool `json:"hold,omitempty"`
	// Failed: the message failed once (maxLeaseAttempts, a failed turn); it
	// stays so for every automatic path, whatever a hook does with it later.
	Failed bool `json:"failed,omitempty"`
	// Shown (a pointer wake's lease, pointerToken): when the owner's rollout
	// showed the pointer's prompt; it keeps the lease for pointerFetchGrace
	// from then (due). A node without pointer wakes ignores it.
	Shown time.Time `json:"shown,omitzero"`
	At    time.Time `json:"at"`
}

// LeaseView is the lease state of one unread message (GET /leases).
type LeaseView struct {
	ID       string    `json:"id"`
	ChatID   string    `json:"chat_id,omitempty"`
	Seat     string    `json:"seat,omitempty"`
	State    string    `json:"state"`
	Owner    string    `json:"owner,omitempty"`
	Via      string    `json:"via,omitempty"`
	Attempts int       `json:"attempts"`
	Deadline time.Time `json:"deadline,omitzero"`
	NextAt   time.Time `json:"next_at,omitzero"`
	Reason   string    `json:"reason,omitempty"`
}

// leaseKey is the book key of message id pending for seat ("" for none).
func leaseKey(seat, id string) string {
	if seat == "" {
		return id
	}
	return seatKey(seat, id)
}

// automatic reports whether a lease by via counts as an attempt.
func automatic(via string) bool { return via != ViaHook }

// contentVia reports whether a lease by via put the message itself into the
// session (its queue, inbox or waiter output): it cannot be withdrawn.
func contentVia(via string) bool { return via == ViaInbox || via == ViaQueue || via == ViaWaiter }

// queuedOwner is the session a lease by contentVia still holds message id
// for (leased, not revoked), or "".
func (b *leaseBook) queuedOwner(id string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if l := b.m[id]; l != nil && l.State == LeaseLeased && contentVia(l.Via) {
		return l.Owner
	}
	return ""
}

// handedTo reports whether a wake put message key into owner's queue or inbox
// and a new wake of owner must not carry it again: owner's turn has it
// (running), or had it and never acknowledged it (running until its deadline:
// retry, "deadline"; owner's hooks, another session or a launch take it); and,
// when the channel keeps what it accepted (unproven: a queue), one still
// leased, failed unproven (queued_stale) or back in retry for any reason but
// a hand-off that failed ("wake_failed": the queue never had it) or a pointer
// that ran unfetched or was lost (reasonUnfetched, reasonLost). The
// emergency stop ("stopped") and the owner's registration lapsing
// ("session_gone") take nothing out of its queue. key is the book key
// (leaseKey: a seat's message has its own record).
//
// A queue prompt is a pointer (pointer.go): it names no message, and "handed"
// means a pointer was queued for the message and is not known consumed or
// lost, or its fetch grace still runs (leased). So no message is named by two
// unconsumed pointers; one whose pointer ran and fetched nothing
// (reasonUnfetched) or was lost (reasonLost) is handed no more, and a new
// pointer may be queued for it. One that failed unproven (queued_stale) stays
// handed: no wake is for it again, a later pointer's fetch still delivers it.
func (b *leaseBook) handedTo(key, owner string, unproven bool) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	l := b.m[key]
	if l == nil || l.Owner != owner || !contentVia(l.Via) {
		return false
	}
	switch l.State {
	case LeaseRunning:
		return true
	case LeaseRetry:
		return l.Reason == "deadline" || (unproven && l.Reason != "wake_failed" && l.Reason != reasonUnfetched && l.Reason != reasonLost)
	case LeaseLeased, LeaseFailed:
		return unproven
	}
	return false
}

// leaseBackoff is the retry delay after attempts automatic leases.
func leaseBackoff(attempts int) time.Duration {
	d := leaseBackoffMin
	for i := 1; i < attempts && d < leaseBackoffMax; i++ {
		d *= 2
	}
	return min(d, leaseBackoffMax)
}

type leaseBook struct {
	path  string
	mu    sync.Mutex
	m     map[string]*Lease
	dirty bool
	// stopped: the node's agents are stopped (Node.SetStopped); no automatic
	// lease is taken.
	stopped bool
}

func newLeaseBook(dir string) *leaseBook {
	b := &leaseBook{m: map[string]*Lease{}}
	if dir != "" {
		b.path = filepath.Join(dir, leaseFile)
	}
	return b
}

// load reads leases.json (missing or unreadable: none).
func (b *leaseBook) load() error {
	if b.path == "" {
		return nil
	}
	var list []*Lease
	if err := readJSON(b.path, &list); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, l := range list {
		if l != nil && l.ID != "" {
			b.m[leaseKey(l.Seat, l.ID)] = l
		}
	}
	return nil
}

// saveLocked writes the book; the caller holds b.mu.
func (b *leaseBook) saveLocked() error {
	b.dirty = false
	if b.path == "" {
		return nil
	}
	list := slices.Collect(maps.Values(b.m))
	slices.SortFunc(list, func(x, y *Lease) int { return strings.Compare(leaseKey(x.Seat, x.ID), leaseKey(y.Seat, y.ID)) })
	if err := writeJSON(b.path, list); err != nil {
		b.dirty = true
		return err
	}
	return nil
}

// touchLocked saves after a change of l: at once for an automatic lease,
// at the next flush for a hook's.
func (b *leaseBook) touchLocked(l *Lease) error {
	if automatic(l.Via) || l.State == LeaseFailed {
		return b.saveLocked()
	}
	b.dirty = true
	return nil
}

// flush saves a book whose last change was not saved yet.
func (b *leaseBook) flush() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.dirty {
		return nil
	}
	return b.saveLocked()
}

// get returns a copy of key's record.
func (b *leaseBook) get(key string) (Lease, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	l, ok := b.m[key]
	if !ok {
		return Lease{}, false
	}
	c := *l
	c.Fails = maps.Clone(l.Fails)
	return c, true
}

// blocked reports whether a lease of key by via must not be taken now: a
// failed message takes no automatic lease, one in its retry backoff no node
// wake (inbox, queue), one leased or running no other owner's.
func (b *leaseBook) blocked(key, owner, via string, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	l, ok := b.m[key]
	if !ok {
		return false
	}
	if l.Failed {
		return automatic(via)
	}
	switch l.State {
	case LeaseRetry:
		return (via == ViaInbox || via == ViaQueue) && now.Before(l.NextAt)
	case LeaseLeased, LeaseRunning:
		return l.Owner != owner && automatic(via) && (l.Hold || l.Deadline.IsZero() || now.Before(l.Deadline))
	}
	return false
}

// take leases key (message id, seat) to owner by via until deadline. It is
// idempotent: the same owner and token again refreshes the deadline. An
// automatic lease counts an attempt (and a waiter wake). A lease another
// owner still holds is not taken; one past its deadline is revoked first.
func (b *leaseBook) take(id, seat, owner, via, token string, deadline, now time.Time) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stopped && automatic(via) {
		return false, nil
	}
	key := leaseKey(seat, id)
	l := b.m[key]
	if l == nil {
		l = &Lease{ID: id, Seat: seat, State: LeasePending}
		b.m[key] = l
	}
	switch l.State {
	case LeaseAcked:
		return false, nil
	case LeaseLeased, LeaseRunning:
		if l.Owner == owner && l.Token == token && l.Via == via {
			if l.State == LeaseLeased {
				l.Deadline = deadline
			}
			return true, b.touchLocked(l)
		}
		switch {
		case l.Owner == owner:
			// The same owner again (a new wake of it): no failure of it.
		case l.kept(now):
			return false, nil
		default:
			b.revokeLocked(l, "deadline", now)
		}
	}
	if l.Failed && automatic(via) {
		return false, nil
	}
	if automatic(via) {
		l.Attempts++
	}
	if via == ViaWaiter {
		if now.Sub(l.WaiterAt) > waiterWakeKeep {
			l.WaiterWakes = 0
		}
		l.WaiterWakes++
		l.WaiterAt = now
	}
	l.State, l.Owner, l.Via, l.Token, l.Deadline, l.NextAt, l.Hold, l.Shown, l.At = LeaseLeased, owner, via, token, deadline, time.Time{}, false, time.Time{}, now
	return true, b.touchLocked(l)
}

// kept reports whether the active lease l is still its owner's at now: a wake
// that put the message into a session's queue or inbox is never reassigned by
// time alone.
func (l *Lease) kept(now time.Time) bool {
	return l.Hold || contentVia(l.Via) || (!l.Deadline.IsZero() && now.Before(l.Deadline))
}

// free reports whether an automatic lease of key by owner would be taken now
// (take).
func (b *leaseBook) free(key, owner string, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	l := b.m[key]
	if l == nil {
		return true
	}
	other := (l.State == LeaseLeased || l.State == LeaseRunning) && l.Owner != owner && l.kept(now)
	return !l.Failed && l.State != LeaseAcked && !other
}

// pointerQueued reports whether l is a message a pointer wake was queued for
// that is not known shown: the pointer is in its owner's queue still, as far
// as the node knows (leased; back in retry for a reason that takes nothing out
// of a queue, handedTo). Not one whose pointer ran (Shown, reasonUnfetched),
// was never queued (wake_failed), was lost (pointerStale, reasonLost), or that
// something else delivered meanwhile (acked).
func (l *Lease) pointerQueued() bool {
	if l.Via != ViaQueue || !pointerToken(l.Token) || !l.Shown.IsZero() {
		return false
	}
	switch l.State {
	case LeaseLeased:
		return true
	case LeaseRetry:
		return l.Reason == "stopped" || l.Reason == "session_gone"
	}
	return false
}

// pointerStale reports whether l is a pointer wake's lease that failed
// unproven (queued_stale): its owner showed no activity for queuedOwnerMax
// with that pointer in its queue. Such a pointer counts as lost: it keeps no
// new one out of the queue (pendingPointer).
func (l *Lease) pointerStale() bool {
	return l.Via == ViaQueue && pointerToken(l.Token) && l.State == LeaseFailed && l.Reason == "queued_stale"
}

// pendingPointer is the wake token of the pointer in owner's queue that is
// not known shown or lost ("" when none is), and when it took the lease
// picked: the latest one a message is still held by (pointerQueued), none of
// whose leases failed unproven (pointerStale). While there is one the node
// queues no other for owner (wakeIdle): that pointer's turn fetches everything
// that waits then.
func (b *leaseBook) pendingPointer(owner string) (string, time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	stale := map[string]bool{}
	for _, l := range b.m {
		if l.Owner == owner && l.pointerStale() {
			stale[l.Token] = true
		}
	}
	token, at := "", time.Time{}
	for _, l := range b.m {
		if l.Owner == owner && l.pointerQueued() && !stale[l.Token] && (token == "" || l.At.After(at) || (l.At.Equal(at) && l.Token > token)) {
			token, at = l.Token, l.At
		}
	}
	return token, at
}

// lost ends owner's leases that wait for the lost pointer of the wake token
// (pointerQueued): the leased ones go back to retry (revokeLocked: a failure
// of owner, their backoff, failed after maxLeaseAttempts), the ones in retry
// already are handed no more (handedTo). It returns the message ids released
// and, of them, the ones now failed.
func (b *leaseBook) lost(owner, token string, now time.Time) (released, failed []string, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, l := range b.m {
		if l.Owner != owner || l.Token != token || !l.pointerQueued() {
			continue
		}
		if l.State == LeaseLeased {
			if b.revokeLocked(l, reasonLost, now) {
				failed = append(failed, l.ID)
			}
		} else {
			l.Reason = reasonLost
		}
		released = append(released, l.ID)
	}
	if len(released) == 0 {
		return nil, nil, nil
	}
	return released, failed, b.saveLocked()
}

// pointerRef names one pointer wake: its session and wake token.
type pointerRef struct {
	owner, token string
}

// orphaned lists the pointers a lease went back to retry under without the
// pointer leaving its owner's queue ("stopped", "session_gone": pointerQueued)
// and has waited for so since queuedOwnerMax: nothing ends such a lease (due
// looks at leased ones only), so past that bound its pointer counts as lost
// (lost) as one whose lease failed unproven does.
func (b *leaseBook) orphaned(now time.Time) []pointerRef {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []pointerRef
	for _, l := range b.m {
		if l.State != LeaseRetry || !l.pointerQueued() || now.Sub(l.At) < queuedOwnerMax {
			continue
		}
		if p := (pointerRef{l.Owner, l.Token}); !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// withToken is the ids of owner's leases by the wake token.
func (b *leaseBook) withToken(owner, token string) []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	for _, l := range b.m {
		if l.Owner == owner && l.Token == token {
			out = append(out, l.ID)
		}
	}
	slices.Sort(out)
	return out
}

// shown marks owner's leases by the pointer wake token that wait for that
// pointer (pointerQueued) as shown at now (its rollout has the pointer's
// prompt): the leased ones stay owner's for pointerFetchGrace from the first
// time (due), and none of them keeps a new pointer out of the queue any more
// (pendingPointer). It reports whether any changed.
func (b *leaseBook) shown(owner, token string, now time.Time) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	changed := false
	for _, l := range b.m {
		if l.Owner == owner && l.Token == token && l.pointerQueued() {
			l.Shown, changed = now, true
		}
	}
	if !changed {
		return false, nil
	}
	return true, b.saveLocked()
}

// start moves owner's leases of ids to running on proof its turn has them
// (token "" matches any token), and to newOwner when set (a launch's
// session). A late proof counts too: a lease revoked from owner (retry, or
// leased by another owner since) that no one acked becomes owner's, running.
// It returns the message ids started, and running ones again.
func (b *leaseBook) start(owner, newOwner, token string, ids []string, now time.Time) ([]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []string
	changed := false
	for _, l := range b.m {
		if !slices.Contains(ids, l.ID) {
			continue
		}
		mine := l.Owner == owner && (token == "" || l.Token == token)
		earlier := l.Owner != owner && l.Fails[owner] > 0 // a lease of owner's was revoked
		if !mine && !earlier {
			continue
		}
		switch {
		case l.State == LeaseRunning && mine:
			out = append(out, l.ID)
		case l.State == LeaseLeased || l.State == LeaseRetry || l.State == LeasePending || (l.State == LeaseFailed && mine):
			l.Owner = owner
			l.State, l.Deadline, l.NextAt, l.At = LeaseRunning, now.Add(runningHold), time.Time{}, now
			if newOwner != "" {
				l.Owner = newOwner
			}
			out = append(out, l.ID)
			changed = true
		}
	}
	if !changed {
		return out, nil
	}
	return out, b.saveLocked()
}

// renew extends the active leases by via of keys to turnLease from now (once
// half of it is gone, so a long turn rarely writes the book): the node still
// runs the turn that has them.
func (b *leaseBook) renew(keys []string, via string, now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, k := range keys {
		l := b.m[k]
		if l == nil || l.Via != via || l.Hold || (l.State != LeaseLeased && l.State != LeaseRunning) {
			continue
		}
		if l.Deadline.Sub(now) < turnLease/2 {
			l.Deadline, l.At, b.dirty = now.Add(turnLease), now, true
		}
	}
}

// hold keeps ids running for session with no deadline, their ack pending
// (holdForAck).
func (b *leaseBook) hold(session string, ids []string, now time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, id := range ids {
		l := b.m[id]
		if l == nil {
			l = &Lease{ID: id, Via: ViaLaunch}
			b.m[id] = l
		}
		l.State, l.Owner, l.Deadline, l.Hold, l.At = LeaseRunning, session, time.Time{}, true, now
	}
	return b.saveLocked()
}

// ack marks the leases of ids acked (the node's) and those of seat's
// messages seatDone (the seat's). A lease still leased by the acking owner was proven by that ack.
func (b *leaseBook) ack(seat string, ids []string, seatDone map[string]bool, now time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	save := false
	mark := func(key string) {
		l := b.m[key]
		if l == nil || l.State == LeaseAcked {
			return
		}
		l.State, l.Deadline, l.NextAt, l.Hold, l.At = LeaseAcked, time.Time{}, time.Time{}, false, now
		save = save || automatic(l.Via)
		b.dirty = true
	}
	for _, id := range ids {
		mark(id)
	}
	if seat != "" {
		for id, done := range seatDone {
			if done {
				mark(leaseKey(seat, id))
			}
		}
	}
	if !save {
		return nil
	}
	return b.saveLocked()
}

// revokeLocked ends l's lease: back to retry with a backoff and one failure of
// its owner, failed after maxLeaseAttempts; a hook's goes back to pending
// without either. It reports whether l is failed now. The caller holds b.mu.
func (b *leaseBook) revokeLocked(l *Lease, reason string, now time.Time) bool {
	if l.State != LeaseLeased && l.State != LeaseRunning {
		return false
	}
	l.Reason, l.Deadline, l.Hold, l.Shown, l.At = reason, time.Time{}, false, time.Time{}, now
	if l.Failed {
		// Failed is terminal: a hook's delivery of it that lapsed leaves it
		// failed (reported already), never back in retry.
		l.State = LeaseFailed
		return false
	}
	if !automatic(l.Via) {
		l.State = LeasePending
		if l.Attempts > 0 {
			l.State = LeaseRetry
		}
		return false
	}
	if l.Fails == nil {
		l.Fails = map[string]int{}
	}
	l.Fails[l.Owner]++
	if l.Attempts >= maxLeaseAttempts {
		l.State, l.Failed = LeaseFailed, true
		return true
	}
	l.State, l.NextAt = LeaseRetry, now.Add(leaseBackoff(l.Attempts))
	return false
}

// revoke ends owner's leases of ids (all of owner's when ids is nil) for
// reason. It returns the message ids now failed.
func (b *leaseBook) revoke(owner string, ids []string, reason string, now time.Time) ([]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var failed []string
	changed := false
	for _, l := range b.m {
		if l.Owner != owner || (ids != nil && !slices.Contains(ids, l.ID)) || (l.State != LeaseLeased && l.State != LeaseRunning) {
			continue
		}
		if b.revokeLocked(l, reason, now) {
			failed = append(failed, l.ID)
		}
		changed = true
	}
	if !changed {
		return nil, nil
	}
	return failed, b.saveLocked()
}

// stop takes no automatic lease any more and releases the active ones (not
// held for an ack): back to retry, due at once, without a failure of their
// owner or an attempt spent. Owner and token stay, so a late proof of the
// owner still counts (start). It returns the released leases.
func (b *leaseBook) stop(now time.Time) ([]leaseEnd, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stopped = true
	var out []leaseEnd
	for _, l := range b.m {
		if (l.State != LeaseLeased && l.State != LeaseRunning) || l.Hold || !automatic(l.Via) {
			continue
		}
		l.State, l.Reason, l.Deadline, l.NextAt, l.Shown, l.At = LeaseRetry, "stopped", time.Time{}, now, time.Time{}, now
		if l.Attempts > 0 {
			l.Attempts--
		}
		out = append(out, leaseEnd{l.Owner, l.ID, "stopped"})
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, b.saveLocked()
}

// resume takes automatic leases again (after stop).
func (b *leaseBook) resume() {
	b.mu.Lock()
	b.stopped = false
	b.mu.Unlock()
}

// fail ends owner's leases of ids as failed (a turn that started and failed:
// it may have acted in part, so nothing delivers it automatically again).
func (b *leaseBook) fail(owner string, ids []string, reason string, now time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, l := range b.m {
		if l.Owner == owner && slices.Contains(ids, l.ID) && (l.State == LeaseLeased || l.State == LeaseRunning) {
			if l.Fails == nil {
				l.Fails = map[string]int{}
			}
			l.Fails[l.Owner]++
			l.State, l.Failed, l.Reason, l.Deadline, l.Hold, l.At = LeaseFailed, true, reason, time.Time{}, false, now
		}
	}
	return b.saveLocked()
}

// staleHolds lists the held leases (holdForAck) whose ack kept failing for
// leaseHoldMax.
func (b *leaseBook) staleHolds(now time.Time) []leaseEnd {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []leaseEnd
	for _, l := range b.m {
		if l.Hold && l.State == LeaseRunning && now.Sub(l.At) > leaseHoldMax {
			out = append(out, leaseEnd{l.Owner, l.ID, "ack_stuck"})
		}
	}
	return out
}

// fails is how often owner's leases of key failed.
func (b *leaseBook) fails(key, owner string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if l := b.m[key]; l != nil {
		return l.Fails[owner]
	}
	return 0
}

// passedOver reports whether owner failed key maxOwnerFails times.
func (b *leaseBook) passedOver(key, owner string) bool {
	return owner != "" && b.fails(key, owner) >= maxOwnerFails
}

// leaseEnd is one lease the sweep ends: its owner, message id and why.
type leaseEnd struct {
	owner, id, reason string
}

// due lists the leases that must end now: past their deadline, owned by a
// session that is not live (gone(owner) true), or queued in a session that
// did nothing for queuedOwnerMax since the lease or its last activity
// (active(owner): its last hook event, or the last write of its rollout
// inside a turn, leaseSweep).
func (b *leaseBook) due(now time.Time, gone func(owner string) bool, active func(owner string) time.Time) []leaseEnd {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []leaseEnd
	for _, l := range b.m {
		if (l.State != LeaseLeased && l.State != LeaseRunning) || l.Hold {
			continue
		}
		switch {
		case gone(l.Owner):
			out = append(out, leaseEnd{l.Owner, l.ID, "session_gone"})
		case l.State == LeaseLeased && !l.Shown.IsZero():
			// A pointer the session's turn was shown: it fetches at once or not
			// at all, and what it did not fetch is free again.
			if now.Sub(l.Shown) >= pointerFetchGrace {
				out = append(out, leaseEnd{l.Owner, l.ID, reasonUnfetched})
			}
		case l.State == LeaseLeased && contentVia(l.Via):
			// The prompt is in the session's queue or inbox: it cannot be
			// withdrawn, so a deadline never reassigns it (a slow turn is no
			// failure). Proof, the session's end, a channel error or the
			// session's silence for queuedOwnerMax ends it (failed: nothing
			// queues an unproven prompt again); a late proof still counts
			// (start).
			since := l.At
			if a := active(l.Owner); a.After(since) {
				since = a
			}
			if now.Sub(since) >= queuedOwnerMax {
				out = append(out, leaseEnd{l.Owner, l.ID, "queued_stale"})
			}
		case !l.Deadline.IsZero() && !now.Before(l.Deadline):
			out = append(out, leaseEnd{l.Owner, l.ID, "deadline"})
		}
	}
	return out
}

// prune drops the records of messages no longer unread (unread(key) false)
// after leaseDoneKeep, and every other record after leaseKeep. A held or
// failed record stays while its message is unread: failed is terminal until a
// person decides (a new record would deliver it automatically again).
func (b *leaseBook) prune(now time.Time, unread func(key string) bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	changed := false
	for k, l := range b.m {
		if (l.Hold || l.Failed) && unread(k) {
			continue
		}
		if now.Sub(l.At) > leaseKeep || (!unread(k) && now.Sub(l.At) > leaseDoneKeep) {
			delete(b.m, k)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return b.saveLocked()
}

// forget drops key's record unless it is acked (Reassign: the owner hands the
// message to a new session, which starts with no attempts or failures).
func (b *leaseBook) forget(key string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	l, ok := b.m[key]
	if !ok || l.State == LeaseAcked {
		return nil
	}
	delete(b.m, key)
	return b.saveLocked()
}

// forgetHook drops key's record only if it is an unacked hook lease held by
// owner (a paused-copy ACK never clears a newer wake, turn, or other owner's
// lease).
func (b *leaseBook) forgetHook(key, owner string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	l, ok := b.m[key]
	if !ok || l.State == LeaseAcked || l.Owner != owner || l.Via != ViaHook || l.Token != "" {
		return nil
	}
	delete(b.m, key)
	return b.saveLocked()
}

// reopen makes the acked records of ids leasable again (their request was
// handed back, reopenStranded): pending, with the attempts they had.
func (b *leaseBook) reopen(ids []string, reason string, now time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	changed := false
	for _, id := range ids {
		if l := b.m[id]; l != nil && l.State == LeaseAcked {
			l.State, l.Owner, l.Token, l.Reason, l.At = LeasePending, "", "", reason, now
			if l.Attempts > 0 {
				l.State = LeaseRetry
			}
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return b.saveLocked()
}

// all returns copies of every record.
func (b *leaseBook) all() map[string]Lease {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]Lease, len(b.m))
	for k, l := range b.m {
		out[k] = *l
	}
	return out
}
