package node

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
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
	n.makeRoomForSeat()
	st := n.seats
	st.mu.Lock()
	if s := st.bySessionLocked(sid); s != nil {
		id, joined := s.ID, s.Joined
		st.mu.Unlock()
		if !joined {
			return SeatView{}, fmt.Errorf("%w: %w (%s)", ErrBadRequest, ErrSessionManaged, s.Label)
		}
		return n.seatView(id)
	}
	if len(st.seats) >= maxSeats {
		st.mu.Unlock()
		return SeatView{}, fmt.Errorf("%w: %w: at most %d seats", ErrBadRequest, ErrSeatLimit, maxSeats)
	}
	label, err := seatLabel("", joinedLabel(provider), st.takenLocked)
	if err != nil {
		st.mu.Unlock()
		return SeatView{}, err
	}
	s := &Seat{ID: "seat-" + randomHex(4), Provider: provider, Label: label, SessionID: sid, Joined: true, CreatedAt: time.Now().UTC()}
	st.seats = append(st.seats, s)
	if err = st.saveLocked(); err != nil {
		st.seats = st.seats[:len(st.seats)-1]
	}
	st.mu.Unlock()
	if err != nil {
		return SeatView{}, err
	}
	n.threads.Drop(sid) // a former seat's thread a person took over is theirs now
	n.log.Info("session joined", "seat", s.ID, "provider", provider, "label", label)
	n.changed("seats")
	return n.seatView(s.ID)
}

// takenLocked reports whether label l names a seat already.
func (st *seatStore) takenLocked(l string) bool {
	return slices.ContainsFunc(st.seats, func(s *Seat) bool { return strings.EqualFold(s.Label, l) || s.ID == l })
}

// makeRoomForSeat drops, when every seat is taken, the oldest joined one whose
// session is gone with nothing waiting for it: a session that ended without
// leave (Gemini reports no end) must not block the chat for good.
func (n *Node) makeRoomForSeat() {
	seats := n.Seats()
	if len(seats) < maxSeats {
		return
	}
	for _, s := range seats {
		if s.Joined && s.Status == SeatOffline && len(s.Pending) == 0 {
			if err := n.RemoveSeat(s.ID); err != nil {
				n.log.Warn("drop a gone joined seat", "seat", s.ID, "err", err)
			}
			return
		}
	}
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

// WaitForReply notes that the author of m, a seat of this node, waits for the
// answer to m in a discuss call, until done: a joined seat has no node turn
// that says so (DiscussSeat asks no one who waits upstream in the same chain).
func (n *Node) WaitForReply(m Message) (done func()) {
	if m.Agent == nil || m.Agent.Seat == "" {
		return func() {}
	}
	st, seat := n.seats, m.Agent.Seat
	st.mu.Lock()
	defer st.mu.Unlock()
	st.waiting[seat] = append(st.waiting[seat], m)
	return func() {
		st.mu.Lock()
		defer st.mu.Unlock()
		list := st.waiting[seat]
		if i := slices.IndexFunc(list, func(o Message) bool { return o.ID == m.ID }); i >= 0 {
			list = slices.Delete(list, i, i+1)
		}
		if st.waiting[seat] = list; len(list) == 0 {
			delete(st.waiting, seat)
		}
	}
}

// joinedForLocked picks the joined seat of provider a discuss of root's chain
// asks, leaving out sender and the ones that wait upstream in that chain
// (unless held: nothing answers by itself then). "" for none; several and
// none named is a SeveralJoinedError.
func (st *seatStore) joinedForLocked(provider, sender, root string, held bool) (string, error) {
	var ids, labels []string
	for _, s := range st.seats {
		if !s.Joined || s.Provider != provider || s.ID == sender {
			continue
		}
		if !held && root != "" && inChain(st.waiting[s.ID], root) {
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
// its attempts are exhausted. Reason is shown to a person as it is.
type SeatDelivery struct {
	Seat   string `json:"seat"`
	Label  string `json:"label"`
	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
}

// seatDelivery is the delivery of r to the seats it asks. A seat with neither
// a receipt nor the message pending (removed, or acknowledged before receipts
// were kept) is left out: nothing says it got the message.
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
		}
	}
	return out
}

// seatPendingState is why m still waits for seat; ok is false when it is not
// pending for it.
func (n *Node) seatPendingState(seat string, m Message) (d SeatDelivery, ok bool) {
	st := n.seats
	st.mu.Lock()
	s := st.getLocked(seat)
	if s == nil || !slices.ContainsFunc(s.Pending, func(p SeatPending) bool { return p.ID == m.ID }) {
		st.mu.Unlock()
		return SeatDelivery{}, false
	}
	c, running, queued, busy, failure := *s, st.run[seat] != nil, st.queued[seat], st.busy[seat], st.errs[seat]
	st.mu.Unlock()
	d = SeatDelivery{Seat: seat, Label: c.Label, State: SeatDeliveryQueued}
	l, _ := n.leases.get(leaseKey(seat, m.ID))
	switch {
	case l.Failed || c.needsHuman():
		d.State, d.Reason = SeatDeliveryFailed, "не удалось передать, попытки исчерпаны"
		if failure != "" {
			d.Reason += ": " + failure
		}
	case c.Stopped:
		d.Reason = "агент остановлен"
	case n.Stopped():
		d.Reason = "агенты на паузе"
	case n.overDepth(m):
		d.Reason = HoldText(HoldAutoLimit)
	case c.Joined:
		d.Reason = n.joinedReason(c.SessionID)
	case queued:
		d.Reason = "ждёт свободного места для запуска"
	case running:
		d.Reason = "агент работает"
	case c.Fails > 0:
		d.Reason = "запуск не удался, будет повтор"
	case busy:
		d.Reason = "сеанс открыт в приложении агента"
	default:
		d.Reason = "ждёт запуска агента"
	}
	return d, true
}

// joinedReason is why a message still waits for joined session sid.
func (n *Node) joinedReason(sid string) string {
	s, live := n.SessionLive(sid)
	switch {
	case !live:
		return "сеанс не на связи — получит, когда его откроют"
	case !s.Idle:
		return "сеанс занят — получит на ближайшем шаге"
	case n.nudger != nil && s.Terminal != "":
		return n.nudgeReason(sid)
	case s.Wake == WakeNextEvent && !s.Inbox:
		return "сеанс ждёт своего человека — получит при следующем обращении"
	}
	return "сеанс сейчас разбудят"
}

// SeatUnreachable is why joined seat takes nothing now, its session being out
// of contact; "" while it is live, or for a seat the node runs.
func (n *Node) SeatUnreachable(seat string) string {
	for _, s := range n.Seats() {
		if s.ID == seat && s.Joined && s.Status == SeatOffline {
			return n.joinedReason(s.SessionID)
		}
	}
	return ""
}

// noteSeatRead records that seat acknowledged the messages ids that asked it
// (seatDelivery's delivered).
func (n *Node) noteSeatRead(seat, label string, ids map[string]bool) {
	noted := false
	for id := range ids {
		ok, err := n.chats.seatRead(id, seat, label)
		if err != nil {
			n.log.Warn("save a seat's receipt", "seat", seat, "id", id, "err", err)
		}
		noted = noted || ok
	}
	if noted {
		n.changed("messages")
	}
}
