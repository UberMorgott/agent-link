package node

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/UberMorgott/agent-link/internal/humantime"
)

// Joined seats: an open session of a person (Claude Code, Codex, Gemini) that
// joined this local chat itself (JoinSeat). It is a seat like the managed
// ones (asked by label, its replies routed back to it), but its session is the
// person's: the node never runs it headless (a second writer would silently
// lose turns), never archives it, and hands it messages only through its own
// hooks and wakes. While the session is not live its messages wait.

// ErrSessionManaged: the session is a seat the node runs itself.
var ErrSessionManaged = errors.New("this session is a seat agent-link runs itself; it takes part already")

// SeveralJoinedError: more than one open session of the provider joined the
// chat and the asker named none; Labels are theirs.
type SeveralJoinedError struct{ Labels []string }

func (e *SeveralJoinedError) Error() string {
	return "several open sessions of this agent are in the chat (" + strings.Join(e.Labels, ", ") + "): ask one by its label with send ask_seats"
}

// joinedLabel is the default label of a joined seat (numbered when taken).
func joinedLabel(provider string) string {
	if provider == ProviderClaude {
		return "Claude Code"
	}
	return ProviderName(provider)
}

// JoinSeat makes live session sid of provider a joined seat of this node; a
// session that joined already keeps its seat.
func (n *Node) JoinSeat(provider, sid string) (SeatView, error) {
	provider, known := ParseProvider(provider)
	switch {
	case n.cfg.Project == "":
		return SeatView{}, ErrNotProject
	case n.cfg.DisableSeats:
		return SeatView{}, ErrSeatsDisabled
	case n.NeedsFolder():
		return SeatView{}, ErrNeedsFolder
	case !known || !validSessionID(sid):
		return SeatView{}, fmt.Errorf("%w: a session joins with its provider and id", ErrBadRequest)
	}
	live := n.sess.liveIDs(time.Now())
	st := n.seats
	st.mu.Lock()
	if s := st.bySessionLocked(sid); s != nil {
		id, joined := s.ID, s.Joined
		var err error
		if joined {
			s.JoinedAt = time.Now().UTC()
			err = st.saveLocked()
		}
		st.mu.Unlock()
		if err != nil {
			return SeatView{}, err
		}
		if !joined {
			return SeatView{}, fmt.Errorf("%w: %w (%s)", ErrBadRequest, ErrSessionManaged, s.Label)
		}
		if err := n.disownJoined(provider, sid); err != nil {
			return SeatView{}, err
		}
		return n.seatView(id)
	}
	before := st.seats
	gone, ok := n.makeRoomLocked(live, nil)
	if !ok {
		st.mu.Unlock()
		return SeatView{}, fmt.Errorf("%w: %w: at most %d seats", ErrBadRequest, ErrSeatLimit, maxSeats)
	}
	label, err := seatLabel("", joinedLabel(provider), st.takenLocked)
	if err != nil {
		st.seats = before
		st.mu.Unlock()
		return SeatView{}, err
	}
	s := &Seat{ID: "seat-" + randomHex(4), Provider: provider, Label: label, SessionID: sid, Joined: true, CreatedAt: time.Now().UTC()}
	st.seats = append(slices.Clip(st.seats), s)
	if err = n.disownJoined(provider, sid); err == nil {
		err = st.saveLocked()
	}
	if err != nil {
		st.seats = before
	} else {
		st.evictLocked(gone, s.ID)
	}
	st.mu.Unlock()
	if err != nil {
		return SeatView{}, err
	}
	n.log.Info("session joined", "seat", s.ID, "provider", provider, "label", label)
	n.changed("seats")
	return n.seatView(s.ID)
}

// disownJoined leaves joining session sid, if it is a former seat's thread, to
// its person: no join without that on disk, as they may leave again at any time.
func (n *Node) disownJoined(provider, sid string) error {
	if provider != ProviderCodex {
		return nil
	}
	return n.threads.Disown(sid)
}

// takenLocked reports whether label l names a seat already.
func (st *seatStore) takenLocked(l string) bool {
	return slices.ContainsFunc(st.seats, func(s *Seat) bool { return strings.EqualFold(s.Label, l) || s.ID == l })
}

// makeRoomLocked takes out, when every seat is taken, the oldest joined one
// whose session is gone (not in live) with nothing waiting for it: a session
// that ended without leave (Gemini reports no end) must not block the chat for
// good. ok is false when there is none but the seats of keep. The caller holds
// st.mu until its new seat is saved, so no message reaches the seat meanwhile;
// it puts the former st.seats back when it adds none, else forgets gone
// (evictLocked).
func (n *Node) makeRoomLocked(live map[string]bool, keep []string) (gone *Seat, ok bool) {
	st := n.seats
	if len(st.seats) < maxSeats {
		return nil, true
	}
	i := slices.IndexFunc(st.seats, func(s *Seat) bool {
		return s.Joined && !s.Stopped && !live[s.SessionID] && len(s.Pending) == 0 && !n.waits.waiting(s.SessionID) && !slices.Contains(keep, s.ID)
	})
	if i < 0 {
		return nil, false
	}
	gone = st.seats[i]
	st.seats = slices.Concat(st.seats[:i], st.seats[i+1:])
	n.log.Info("a joined session out of contact gives its place", "seat", gone.ID, "label", gone.Label)
	return gone, true
}

// evictLocked forgets gone (nil: none), whose place seat id took; UndoSeat
// gives it back.
func (st *seatStore) evictLocked(gone *Seat, id string) {
	if gone != nil {
		st.forgetLocked(gone)
		st.evicted[id] = gone
	}
}

// UndoSeat takes out seat id, just added by a call that failed, and gives its
// place back to the seat that made room for it.
func (n *Node) UndoSeat(id string) error {
	st := n.seats
	st.mu.Lock()
	gone := st.evicted[id]
	st.mu.Unlock()
	err := n.RemoveSeat(id)
	if gone == nil {
		return err
	}
	st.mu.Lock()
	back := len(st.seats) < maxSeats && st.bySessionLocked(gone.SessionID) == nil // else it is taken, or the session joined again
	if back {
		if st.takenLocked(gone.Label) {
			gone.Label, _ = seatLabel("", joinedLabel(gone.Provider), st.takenLocked)
		}
		st.seats = append(slices.Clone(st.seats), gone)
		slices.SortStableFunc(st.seats, func(a, b *Seat) int { return a.CreatedAt.Compare(b.CreatedAt) })
		delete(st.left, gone.ID)
		err = errors.Join(err, st.saveLocked())
	}
	st.mu.Unlock()
	if back {
		n.changed("seats")
	}
	return err
}

// JoinedSeat is the joined seat of session sid, "" for none.
func (n *Node) JoinedSeat(sid string) string {
	st := n.seats
	st.mu.Lock()
	defer st.mu.Unlock()
	if s := st.bySessionLocked(sid); s != nil && s.Joined {
		return s.ID
	}
	return ""
}

// AdoptSession registers session sid, live in from, in this node too, with
// the same wake, inbox and folder: its hooks and wakes reach it here from now
// on (each later registration comes from the hooks). It reports false when
// sid is not live there.
func (n *Node) AdoptSession(from *Node, sid string) (bool, error) {
	r := from.sess
	r.mu.Lock()
	s := r.sessions[sid]
	if s == nil || !s.live(time.Now()) {
		r.mu.Unlock()
		return false, nil
	}
	req := SessionRequest{SessionID: sid, Provider: s.Provider, Folder: s.Folder, Wake: cmp.Or(s.Asked, s.Wake), TTLSec: s.TTLSec, Idle: s.Idle,
		CodexHome: s.CodexHome, Native: s.Native, Agents: slices.Clone(s.Agents), Model: s.Model, Terminal: s.Terminal, TerminalPID: s.TerminalPID}
	if a, ok := r.inbox[sid]; ok {
		req.InboxSocket, req.InboxToken = a.socket, a.token
	}
	r.mu.Unlock()
	_, err := n.RegisterSession(req)
	return true, err
}

// WaitBook is who waits in discuss calls: per asking session, the questions
// whose answers its calls wait for. A joined seat has no node turn that says
// so, and two that ask each other would wait until the timeout (DiscussSeat). The nodes of one app share it (SetWaits): a wait outlives a
// restart of its node.
type WaitBook struct {
	mu sync.Mutex
	m  map[string][]*replyWait
}

// replyWait is one waiting call: it lasts while a request for the answer is
// open, and until until between two of them; end is when the caller gives up.
type replyWait struct {
	id         string // the question
	open       int
	until, end time.Time
}

func (w *replyWait) holds(now time.Time) bool { return w.open > 0 || now.Before(w.until) }

// waitGap is how long a waiting call may go without a request for its answer: a
// caller silent for longer is gone.
const waitGap = 10 * time.Second

// NewWaitBook is an empty WaitBook.
func NewWaitBook() *WaitBook { return &WaitBook{m: map[string][]*replyWait{}} }

// SetWaits shares book w with this node. It must be set before Serve or Run.
func (n *Node) SetWaits(w *WaitBook) { n.waits = w }

// getLocked is session's wait for question id, made when missing.
func (b *WaitBook) getLocked(session, id string) *replyWait {
	for _, w := range b.m[session] {
		if w.id == id {
			return w
		}
	}
	w := &replyWait{id: id}
	b.m[session] = append(b.m[session], w)
	return w
}

// pruneLocked drops the waits that ended.
func (b *WaitBook) pruneLocked(now time.Time) {
	for session, list := range b.m {
		if list = slices.DeleteFunc(list, func(w *replyWait) bool { return !w.holds(now) }); len(list) == 0 {
			delete(b.m, session)
		} else {
			b.m[session] = list
		}
	}
}

// waiting reports whether a call of session, or of a subagent of it, waits.
func (b *WaitBook) waiting(session string) bool {
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.ContainsFunc(b.m[session], func(w *replyWait) bool { return w.holds(now) })
}

// askerSession is the session that wrote m, or whose subagent did: it waits for
// the answer, in every chat it joined.
func (n *Node) askerSession(m Message) string {
	r, _ := n.chats.message(m.ID)
	return r.Session
}

// ExpectReply notes that the author of m, just sent, waits up to d for its
// answer; its first request for it (WaitForReply) follows within waitGap.
func (n *Node) ExpectReply(m Message, d time.Duration) {
	session, now := n.askerSession(m), time.Now()
	if session == "" || d <= 0 {
		return
	}
	b := n.waits
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pruneLocked(now)
	w := b.getLocked(session, m.ID)
	w.end = now.Add(d)
	w.until = now.Add(min(d, waitGap))
}

// WaitForReply notes that a request of the author of m waits for the answer to
// m, until done: the wait is over then, unless KeepWaiting said otherwise.
func (n *Node) WaitForReply(m Message) (done func()) {
	session := n.askerSession(m)
	if session == "" {
		return func() {}
	}
	b := n.waits
	b.mu.Lock()
	defer b.mu.Unlock()
	w := b.getLocked(session, m.ID)
	w.open++
	w.until = time.Time{}
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		w.open--
		b.pruneLocked(time.Now())
	}
}

// KeepWaiting notes that the request waiting for the answer to m ends without
// it: a caller whose own time (ExpectReply) is not over asks again.
func (n *Node) KeepWaiting(m Message) {
	session := n.askerSession(m)
	b := n.waits
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, w := range b.m[session] {
		if w.id != m.ID {
			continue
		}
		if w.until = time.Now().Add(waitGap); w.until.After(w.end) {
			w.until = w.end
		}
	}
}

// joinedForLocked picks the joined seat of provider a discuss asks, leaving out
// sender and the ones whose session waits for an answer itself, in whatever
// chain or chat (unless held: nothing answers by itself then). "" for none;
// several and none named is a SeveralJoinedError.
func (n *Node) joinedForLocked(provider, sender string, held bool) (string, error) {
	var ids, labels []string
	for _, s := range n.seats.seats {
		if !s.Joined || s.Provider != provider || s.ID == sender {
			continue
		}
		if !held && n.waits.waiting(s.SessionID) {
			continue
		}
		ids, labels = append(ids, s.ID), append(labels, s.Label)
	}
	switch len(ids) {
	case 0:
		return "", nil
	case 1:
		return ids[0], nil
	}
	return "", &SeveralJoinedError{Labels: labels}
}

// inChain reports whether a message of list is in the automatic chain of root.
func inChain(list []Message, root string) bool {
	return slices.ContainsFunc(list, func(m Message) bool { return cmp.Or(m.RootID, m.ID) == root })
}

// Seat delivery states (SeatDelivery.State).
const (
	SeatDeliveryQueued    = "queued"
	SeatDeliveryDelivered = "delivered"
	SeatDeliveryFailed    = "failed"
)

// SeatDelivery is how this node's own message reached one of the seats it
// asks: delivered once the seat's session or turn acknowledged it, failed when
// its attempts are exhausted or the seat left the chat before it did. Reason is
// worded for a person; the API an agent calls answers with agentReason of it.
type SeatDelivery struct {
	Seat   string `json:"seat"`
	Label  string `json:"label"`
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
	// Paused: it waits for a person, past the hop limit (seatPaused).
	Paused bool `json:"paused,omitempty"`
}

// seatDelivery is the delivery of r to the seats it asks. A seat with neither
// a receipt nor the message pending (removed or acknowledged before these were
// kept) is left out: nothing says it got the message.
func (n *Node) seatDelivery(r chatRecord) []SeatDelivery {
	if n.cfg.DisableSeats || len(r.Message.AskSeats) == 0 {
		return nil
	}
	var out []SeatDelivery
	for _, id := range r.Message.AskSeats {
		if label, ok := r.SeatRead[id]; ok {
			out = append(out, SeatDelivery{Seat: id, Label: label, State: SeatDeliveryDelivered})
			continue
		}
		if d, ok := n.seatPendingState(id, r.Message); ok {
			out = append(out, d)
		} else if label, ok := r.SeatLeft[id]; ok {
			out = append(out, SeatDelivery{Seat: id, Label: label, State: SeatDeliveryFailed, Reason: whyLeft})
		}
	}
	return out
}

// SendResult is the answer to POST /send: the message, how it reaches the
// local agents it goes to, and a Note when it is held (HoldReason), goes to
// none of them or is not in the agents' language (LanguageNote).
type SendResult struct {
	Message
	SeatDelivery []SeatDelivery `json:"seat_delivery,omitempty"`
	Note         string         `json:"note,omitempty"`
}

// noteNobody: only asked seats and the author of the message replied to get a
// message, so one that names nobody stays in the history.
const noteNobody = "no agent gets this message, it stays in the chat history only; to reach agents set ask_seats (labels or \"all\") or reply_to"

// SendResult describes m, just sent by this node, as POST /send answers.
func (n *Node) SendResult(m Message) (res SendResult) {
	res.Message = m
	if m.ChatID == "" || n.cfg.DisableSeats {
		return res
	}
	r, ok := n.chats.message(m.ID)
	if !ok {
		return res
	}
	defer func() { res.SeatDelivery = forAgent(res.SeatDelivery) }()
	res.Note = n.LanguageNote(m)
	if m.HoldReason != "" {
		res.Note = strings.TrimSuffix(n.HoldNote(m.HoldReason)+"; "+res.Note, "; ")
	}
	res.SeatDelivery = n.seatDelivery(r)
	author := n.repliedSeat(m.ReplyTo) // informed by a reply (deliverToSeats)
	if author != "" && !slices.Contains(m.AskSeats, author) {
		if d, ok := n.seatPendingState(author, m); ok {
			res.SeatDelivery = append(res.SeatDelivery, d)
		} else if l, _ := n.leases.get(leaseKey(author, m.ID)); l.State == LeaseAcked { // it was quick
			for _, s := range n.seatList() {
				if s.ID == author {
					res.SeatDelivery = append(res.SeatDelivery, SeatDelivery{Seat: author, Label: s.Label, State: SeatDeliveryDelivered})
				}
			}
		}
	}
	if len(m.AskSeats) > 0 || m.ReplyTo != "" {
		return res
	}
	c, err := n.Chat(m.ChatID)
	if err != nil || slices.ContainsFunc(c.Participants, func(p string) bool { return p != n.cfg.Node }) {
		return res
	}
	if slices.ContainsFunc(n.seatList(), func(s Seat) bool { return m.Agent == nil || s.ID != m.Agent.Seat }) {
		res.Note = noteNobody
	}
	return res
}

// seatPendingState is why m still waits for seat; ok is false when it is not
// pending for it.
func (n *Node) seatPendingState(seat string, m Message) (d SeatDelivery, ok bool) {
	st := n.seats
	st.mu.Lock()
	s := st.getLocked(seat)
	at := -1
	if s != nil {
		at = slices.IndexFunc(s.Pending, func(p SeatPending) bool { return p.ID == m.ID })
	}
	if at < 0 {
		st.mu.Unlock()
		return SeatDelivery{}, false
	}
	p := s.Pending[at]
	c, running, queued, busy, failure := *s, st.run[seat] != nil, st.queued[seat], st.busy[seat], st.errs[seat]
	st.mu.Unlock()
	d = SeatDelivery{Seat: seat, Label: c.Label, State: SeatDeliveryQueued}
	l, _ := n.leases.get(leaseKey(seat, m.ID))
	switch {
	case l.Failed || c.needsHuman():
		d.State, d.Reason = SeatDeliveryFailed, whyHuman
		if c.Joined { // nothing to start: its session takes it itself
			d.Reason = whyExhausted
		}
		if failure != "" {
			d.Reason += ": " + failure
		}
	case c.Stopped:
		d.Reason = whyStopped
	case n.Stopped():
		d.Reason = whyPaused
	case n.seatPaused(p, m):
		d.Paused, d.Reason = true, HoldText(HoldAutoLimit)+limitSuffix(n.maxDepth())
	case c.Joined:
		d.Reason = n.joinedReason(c.SessionID)
		if l.State == LeaseRetry && l.Reason == "wake_failed" && (d.Reason == whyPerson || d.Reason == nudgeWaits) {
			d.Reason = whyWake
		}
	case queued:
		d.Reason = whySlot
	case running && (l.State == LeaseLeased || l.State == LeaseRunning):
		d.Reason = whyRunning
	case running:
		d.Reason = whyOther
	case busy && c.Provider == ProviderAgy && errors.Is(agyPresence(agyHome(), c.SessionID), errAgyUnsure):
		d.Reason = whyUnsure
	case busy:
		d.Reason = whyOpen
	case !c.RetryAt.IsZero():
		d.Reason = whyRetry + " " + humantime.Format(c.RetryAt)
	default:
		d.Reason = whyStarting
	}
	return d, true
}

// joinedReason is why a message still waits for joined session sid.
func (n *Node) joinedReason(sid string) string {
	s, live := n.SessionLive(sid)
	switch {
	case !live:
		return whyOffline
	case !s.Idle:
		return whyBusy
	case n.nudger != nil && s.Terminal != "":
		return n.nudgeReason(sid)
	case s.Wake == WakeNextEvent && !s.Inbox:
		return whyPerson
	}
	return nudgeWaits
}

// AnswersAlone reports whether joined session sid takes a message without its
// person: it is live, and busy (at its next step) or can still be woken
// (joinedReason, wakeSpent).
func (n *Node) AnswersAlone(sid string) bool {
	s, live := n.SessionLive(sid)
	return live && (!s.Idle || n.nudger != nil && s.Terminal != "" || (s.Wake != WakeNextEvent || s.Inbox) && !s.wakeSpent(time.Now()))
}

// SeatUnreachable is why joined seat takes nothing now, its session being out
// of contact, in an agent's words; "" while it is live, or for a seat the node
// runs.
func (n *Node) SeatUnreachable(seat string) string {
	for _, s := range n.Seats() {
		if s.ID == seat && s.Joined && s.Status == SeatOffline {
			return agentReason(n.joinedReason(s.SessionID))
		}
	}
	return ""
}

// noteSeatRead records that seat acknowledged the messages ids that asked it
// (seatDelivery's delivered); it reports whether any receipt is new. A receipt
// that cannot be written costs the status shown alone: the message was read.
func (n *Node) noteSeatRead(seat, label string, ids map[string]bool) (noted bool) {
	for id := range ids {
		ok, err := n.chats.seatRead(id, seat, label)
		if err != nil {
			n.log.Warn("save a seat's receipt", "seat", seat, "id", id, "err", err)
		}
		noted = noted || ok
	}
	return noted
}

// noteSeatLeft records that seat left the chat before it took message id, which
// asked it (seatDelivery's final failed); it reports whether that is new.
func (n *Node) noteSeatLeft(id, seat, label string) bool {
	ok, err := n.chats.seatLeft(id, seat, label)
	if err != nil {
		n.log.Warn("record that a seat left", "seat", seat, "id", id, "err", err)
	}
	return ok
}

// dropReadPending takes out of the seats' queues what a receipt, or the acked
// lease of a message that only informed the seat (it has no receipt), says was
// read: the node died between that and the removal (seatAck).
func (n *Node) dropReadPending() {
	st := n.seats
	st.mu.Lock()
	defer st.mu.Unlock()
	dropped := false
	for _, s := range st.seats {
		read := map[string]bool{}
		for _, p := range s.Pending {
			r, _ := n.chats.message(p.ID)
			l, _ := n.leases.get(leaseKey(s.ID, p.ID))
			if _, ok := r.SeatRead[s.ID]; ok || l.State == LeaseAcked {
				read[p.ID] = true
			}
		}
		if len(read) == 0 {
			continue
		}
		dropped = true
		if err := n.leases.ack(s.ID, nil, read, time.Now()); err != nil {
			n.log.Warn("save leases", "err", err)
		}
		s.Pending = slices.DeleteFunc(s.Pending, func(p SeatPending) bool { return read[p.ID] })
	}
	if dropped {
		if err := st.saveLocked(); err != nil {
			n.log.Warn("save seats; saved again later", "err", err)
		}
	}
}
