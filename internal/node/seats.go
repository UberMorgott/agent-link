package node

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Seats: the local agents (Claude Code, Codex, Gemini) a person added to the project
// conversation of this node. A seat is one agent session in the project
// folder, shown as "<node> · <label>"; it is no network peer: peers see its
// messages as this node's, with Message.Agent naming it.
//
//   - The person adds a seat (AddSeat): the node opens a new session of its
//     provider in the folder (DirectLauncher, the desktop app's CLI) with an
//     introduction, and keeps its session id.
//   - A message asks seats by Message.AskSeats (send --ask-seat, discuss): each asked seat gets it (Seat.Pending), never another
//     session. A reply (ReplyTo) to a seat's message goes back to that seat: a
//     person's reply asks it, an agent's informs it.
//   - A message from a peer that replies to a seat's message goes to that
//     seat (receiveChat, seatsForIncoming), assigned to it so no other session
//     or the worker answers it too.
//   - A seat whose session is live gets its messages through the session's
//     hooks and wakes (unreadFor, claimLocked, Ack); one that is not is run by
//     the node (seatsDue): a headless turn resuming its session with the
//     messages as the prompt (WakePrompt). The turn claims them first (a hook
//     of the session registering meanwhile does not take them too), acknowledges
//     them when it succeeds and frees them when it fails.
//   - A session that is not live but open in the agent's app (its transcript
//     written since the node's last turn of it, seatOccupied) is not resumed:
//     two writers of one session. Its messages wait for its hooks (SeatBusy).
//   - A failed turn is tried again after seatRetry; after the last it waits
//     for a person (SeatNeedsHuman: a new message or Start). An ask its turns
//     give no reply to spends its own tries only (maxLeaseAttempts).
//   - Agents asking each other form an automatic chain like any other
//     (inheritChain; a seat's message continues the one it was asked by):
//     past the project's hop limit, if it has one, a request waits for a person (Paused), so two seats
//     never talk forever. It is unanswered work: a person's reply in its chain
//     or the owner's Start lets it run (releasePaused).
//   - The setup turn of a new seat (its introduction alone) posts nothing: the
//     node refuses its sends (senderAgent).
//   - Stop ends a running turn and holds the seat's messages; Start resumes.

// Seat statuses (SeatView.Status).
const (
	SeatActive     = "active"      // its session is live and in a turn
	SeatIdle       = "idle"        // its session is live and waits
	SeatRunning    = "running"     // the node runs a turn of it
	SeatOffline    = "closed"      // no live session: the node runs it for a message (a joined one is out of contact)
	SeatStopped    = "stopped"     // stopped by the person
	SeatBusy       = "busy"        // open in the agent's app: its messages wait for its hooks
	SeatNeedsHuman = "needs_human" // its turns kept failing (a new message or Start runs it again), or every message's lease failed (Start runs them again)
	SeatPaused     = "paused"      // every message for it is past the hop limit: it waits for a person
)

// maxSeats bounds the seats of a node.
const maxSeats = 8

// ErrUnknownSeat: no seat with that id or label.
var ErrUnknownSeat = errors.New("unknown seat")

// ErrSeatsDisabled: the project has no seats (config.DisableSeats: a network
// project, whose agents are the sessions its members open).
var ErrSeatsDisabled = errors.New("seats are off in this project")

// ErrSeatLimit: the node has maxSeats seats already.
var ErrSeatLimit = errors.New("seat limit reached")

// Seat is one local agent of the project conversation.
type Seat struct {
	ID        string    `json:"id"`
	Provider  string    `json:"provider"`
	Label     string    `json:"label"`
	SessionID string    `json:"session_id,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	Stopped   bool      `json:"stopped,omitempty"`
	// Joined: an open session of a person that joined the chat itself
	// (JoinSeat): the node never runs, resumes or archives it.
	Joined bool `json:"joined,omitempty"`
	// JoinedAt is when it joined last; joining again counts as use.
	JoinedAt time.Time `json:"joined_at,omitzero"`
	// Pending are the messages for it not yet acknowledged, oldest first; an ask
	// its turn gave no reply to goes to the end (endTurn).
	Pending []SeatPending `json:"pending,omitempty"`
	// LastTurn is when the node's last turn of it ended (seatOccupied); Fails
	// its failed turns in a row, one that ran but gave no reply (ErrNoReply)
	// not counted; RetryAt when the next is tried after either (seatRetry).
	LastTurn time.Time `json:"last_turn,omitempty"`
	Fails    int       `json:"fails,omitempty"`
	RetryAt  time.Time `json:"retry_at,omitempty"`
	// Dormant: its unused thread was deleted (ForgetThread): it gets a new one
	// with its next message, not before.
	Dormant bool `json:"dormant,omitempty"`
}

// needsHuman reports whether s's turns failed past its automatic tries.
func (s *Seat) needsHuman() bool { return s.Fails > len(seatRetry) }

// SeatPending is one message for a seat: Ask when it asks the seat to answer
// (else it informs, e.g. a reply to the seat's own message).
type SeatPending struct {
	ID  string    `json:"id"`
	Ask bool      `json:"ask,omitempty"`
	At  time.Time `json:"at"`
	// Released: a person let this ask run past the hop limit (releasePaused).
	Released bool `json:"released,omitempty"`
	// Shown: the seat's session read the ask while it was paused: not listed to
	// it again until it may answer.
	Shown bool `json:"shown,omitempty"`
}

// SeatView is a seat as the app shows it.
type SeatView struct {
	Seat
	Status string `json:"status"`
	// Error is why the node's last turn of it failed; it runs again at RetryAt,
	// for a new message or at Start.
	Error string `json:"error,omitempty"`
	// TurnQueued: its turn (Status running) waits for a slot of the node's
	// turn cap (TurnGate).
	TurnQueued bool `json:"turn_queued,omitempty"`
}

// SeatRequest is the body of adding a seat.
type SeatRequest struct {
	Provider string `json:"provider"`
	Label    string `json:"label,omitempty"`
	// Open shows the session in the agent's desktop app.
	Open bool `json:"open,omitempty"`
	// Defer adds the seat without starting its first turn: the caller queues
	// a message for it first and then calls StartSeat, so the first turn has it.
	Defer bool `json:"-"`
}

type seatStore struct {
	path string

	mu    sync.Mutex
	seats []*Seat
	// run: the node's running turn per seat; errs: its last failure; busy:
	// its session is open in the agent's app (seatOccupied); quiet: its turn
	// is its setup alone, which posts nothing; deferred: added with Defer and not
	// started yet, so seatsDue leaves it to StartSeat.
	run    map[string]context.CancelFunc
	queued map[string]bool // a turn in run waits for a TurnGate slot
	errs   map[string]string
	busy   map[string]bool
	quiet  map[string]bool
	// reword: seats whose last posted answer to an agent was not English: their
	// next turn is told so (memory only: a restart forgets it).
	reword   map[string]bool
	deferred map[string]bool
	// marks: per seat and message (seatKey), a hook's claim, the node's wake
	// of the seat's session with it (claimLocked) or the node's turn of it
	// (hold, no owner: the key names the seat).
	marks map[string]hold
	// handling: per seat, the messages the node's running turn of it handles:
	// the base of the chain of its messages without a reply (seatTurnBase).
	handling map[string][]Message
	// gated: seats whose running turn holds a TurnGate slot; lent: the ones
	// that lent it while they wait for a discuss answer (LendTurn).
	gated, lent map[string]bool
	// doing: what each running node turn does (its agent's stream: setSeatDoing).
	doing map[string]agentDoing
	// left: the labels of the seats removed since the start: a message sent
	// while its seat left still says whom it was for (queueSeats).
	left map[string]string
	// evicted: per seat, the joined one that made room for it (UndoSeat).
	evicted map[string]*Seat
	// ran: the model and reasoning effort each seat's latest turn ran with, as
	// its agent reported them (setSeatRan); stamped on the seat's messages.
	ran map[string]AgentRef
	// dirty: the last save failed; seatsDue saves again.
	dirty bool
	// pauseLogged: seats whose hop-limit pause seatsDue logged (once per pause).
	pauseLogged map[string]bool
	// bad: a corrupt seats.json moved aside at open (readRecord).
	bad []string
}

func seatKey(seat, id string) string { return seat + "/" + id }

func openSeats(dir string) (*seatStore, error) {
	st := &seatStore{path: filepath.Join(dir, "seats.json"), run: map[string]context.CancelFunc{}, queued: map[string]bool{}, errs: map[string]string{},
		busy: map[string]bool{}, quiet: map[string]bool{}, reword: map[string]bool{}, deferred: map[string]bool{}, marks: map[string]hold{}, pauseLogged: map[string]bool{},
		handling: map[string][]Message{}, gated: map[string]bool{}, lent: map[string]bool{}, doing: map[string]agentDoing{}, left: map[string]string{}, evicted: map[string]*Seat{}, ran: map[string]AgentRef{}}
	if _, err := readRecord(st.path, &st.seats, &st.bad); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return st, nil
}

// saveLocked writes seats.json; a failure leaves the store dirty, saved again
// by seatsDue, so what is in memory reaches the disk.
func (st *seatStore) saveLocked() error {
	if st.seats == nil {
		st.seats = []*Seat{}
	}
	err := writeJSON(st.path, st.seats)
	st.dirty = err != nil
	return err
}

func (st *seatStore) getLocked(id string) *Seat {
	for _, s := range st.seats {
		if s.ID == id {
			return s
		}
	}
	return nil
}

// bySessionLocked is the seat of live session sid, nil for none.
func (st *seatStore) bySessionLocked(sid string) *Seat {
	if sid == "" {
		return nil
	}
	for _, s := range st.seats {
		if s.SessionID == sid {
			return s
		}
	}
	return nil
}

// Seats lists this node's seats with their status.
func (n *Node) Seats() []SeatView {
	now := time.Now()
	type live struct{ ok, idle bool }
	sess := map[string]live{}
	n.sess.mu.Lock()
	for id, s := range n.sess.sessions {
		if s.live(now) {
			sess[id] = live{true, s.Idle}
		}
	}
	n.sess.mu.Unlock()
	st := n.seats
	st.mu.Lock()
	out := make([]SeatView, 0, len(st.seats))
	for _, s := range st.seats {
		c := *s
		c.Pending = slices.Clone(s.Pending)
		v := SeatView{Seat: c, Error: st.errs[s.ID], TurnQueued: st.queued[s.ID]}
		l := sess[s.SessionID]
		switch {
		case s.Stopped:
			v.Status = SeatStopped
		case st.run[s.ID] != nil:
			v.Status = SeatRunning
		case l.ok && l.idle:
			v.Status = SeatIdle
		case l.ok:
			v.Status = SeatActive
		case s.Joined:
			v.Status = SeatOffline
		case s.needsHuman():
			v.Status = SeatNeedsHuman
		case st.busy[s.ID] && len(s.Pending) > 0:
			v.Status = SeatBusy
		default:
			v.Status = SeatOffline
		}
		out = append(out, v)
	}
	st.mu.Unlock()
	for i := range out {
		switch {
		case out[i].Joined || out[i].Status != SeatOffline && out[i].Status != SeatBusy:
		case n.seatAllFailed(out[i].ID, out[i].Pending):
			out[i].Status = SeatNeedsHuman
		case out[i].Status == SeatOffline && n.seatAllPaused(out[i].Pending):
			out[i].Status = SeatPaused
		}
	}
	return out
}

// seatAllFailed reports whether seat has messages to answer and the lease of
// every one failed (a turn that died with the node, or spent its attempts): no
// turn runs for them until a person starts the seat (StartSeat). A message
// past the hop limit waits for a person anyway and does not count.
func (n *Node) seatAllFailed(seat string, pend []SeatPending) bool {
	failed := 0
	for _, p := range pend {
		if l, _ := n.leases.get(leaseKey(seat, p.ID)); l.Failed {
			failed++
			continue
		}
		if rec, ok := n.chats.message(p.ID); ok && !n.seatPaused(p, rec.Message) {
			return false
		}
	}
	return failed > 0
}

// forgetSeatLeases drops the failed lease records of seat's messages ids: a person
// decided they run again (StartSeat, the same message queued again), with no
// attempts or failure.
func (n *Node) forgetSeatLeases(seat string, ids []string) {
	changed := false
	for _, id := range ids {
		k := leaseKey(seat, id)
		if l, ok := n.leases.get(k); !ok || !l.Failed {
			continue // a running turn keeps its lease
		}
		if err := n.leases.forget(k); err != nil {
			n.log.Warn("save leases", "err", err)
		}
		changed = true
	}
	if changed {
		n.changed("leases")
	}
}

// seatAllPaused reports whether pend has messages and every one waits for a
// person (seatPaused): no turn runs for them.
func (n *Node) seatAllPaused(pend []SeatPending) bool {
	if len(pend) == 0 {
		return false
	}
	for _, p := range pend {
		rec, ok := n.chats.message(p.ID)
		if !ok || !n.seatPaused(p, rec.Message) {
			return false
		}
	}
	return true
}

// seatLabel is label cleaned, or base (numbered when taken).
func seatLabel(label, base string, taken func(string) bool) (string, error) {
	label = strings.TrimSpace(label)
	if label != "" {
		if utf8.RuneCountInString(label) > 32 || strings.ContainsAny(label, ",\n\r\t@") {
			return "", fmt.Errorf("%w: invalid label", ErrBadRequest)
		}
		if taken(label) {
			return "", fmt.Errorf("%w: label %q taken", ErrBadRequest, label)
		}
		return label, nil
	}
	for i := 1; ; i++ {
		l := base
		if i > 1 {
			l = fmt.Sprintf("%s %d", base, i)
		}
		if !taken(l) {
			return l, nil
		}
	}
}

// ParseProvider is the provider a person or an agent names (gemini is an alias
// of agy); ok is false for an unknown one.
func ParseProvider(name string) (provider string, ok bool) {
	switch name {
	case ProviderClaude, ProviderCodex, ProviderAgy:
		return name, true
	case "gemini":
		return ProviderAgy, true
	}
	return "", false
}

// ProviderName is how a provider is shown: Claude, Codex, Gemini.
func ProviderName(p string) string {
	switch p {
	case ProviderClaude:
		return "Claude"
	case ProviderCodex:
		return "Codex"
	case ProviderAgy:
		return "Gemini"
	}
	return p
}

// AddSeat adds a seat of req.Provider and starts its session (StartSeat)
// unless req.Defer.
func (n *Node) AddSeat(req SeatRequest) (SeatView, error) {
	ids, err := n.AddSeats([]SeatRequest{req}, nil)
	switch {
	case err != nil:
		return SeatView{}, err
	case req.Defer:
		return n.seatView(ids[0])
	}
	return n.StartSeat(ids[0], req.Open)
}

// AddSeats adds a seat for each of reqs, or none of them, and starts none; the
// seats of keep never make room for them (makeRoomLocked).
func (n *Node) AddSeats(reqs []SeatRequest, keep []string) (ids []string, err error) {
	switch {
	case n.cfg.Project == "":
		return nil, ErrNotProject
	case n.cfg.DisableSeats:
		return nil, ErrSeatsDisabled
	case n.NeedsFolder():
		return nil, ErrNeedsFolder
	}
	live := n.sess.liveIDs(time.Now())
	st := n.seats
	st.mu.Lock()
	before := st.seats
	defer func() {
		if err != nil {
			st.seats = before
		}
		st.mu.Unlock()
		if err == nil {
			n.changed("seats")
		}
	}()
	added, gone := make([]*Seat, len(reqs)), make([]*Seat, len(reqs))
	for i, req := range reqs {
		provider, known := ParseProvider(req.Provider)
		if !known {
			return nil, fmt.Errorf("%w: provider must be %q, %q or %q", ErrBadRequest, ProviderClaude, ProviderCodex, ProviderAgy)
		}
		var ok bool
		if gone[i], ok = n.makeRoomLocked(live, keep); !ok {
			return nil, fmt.Errorf("%w: %w: at most %d seats", ErrBadRequest, ErrSeatLimit, maxSeats)
		}
		label, err := seatLabel(req.Label, ProviderName(provider), st.takenLocked)
		if err != nil {
			return nil, err
		}
		added[i] = &Seat{ID: "seat-" + randomHex(4), Provider: provider, Label: label, CreatedAt: time.Now().UTC()}
		st.seats = append(slices.Clip(st.seats), added[i])
	}
	if err := st.saveLocked(); err != nil {
		return nil, err
	}
	for i, req := range reqs {
		s := added[i]
		st.evictLocked(gone[i], s.ID)
		if req.Defer {
			st.deferred[s.ID] = true
		}
		ids = append(ids, s.ID)
		n.log.Info("seat added", "seat", s.ID, "provider", s.Provider, "label", s.Label)
	}
	return ids, nil
}

// StartSeat lets seat id run again (after StopSeat or a failed turn). A seat
// without a session gets one: a turn with its introduction (and its pending
// messages). open shows the session in the desktop app. A joined seat only gets
// its messages again: its session takes them.
func (n *Node) StartSeat(id string, open bool) (SeatView, error) {
	if n.cfg.DisableSeats {
		return SeatView{}, ErrSeatsDisabled
	}
	st := n.seats
	st.mu.Lock()
	s := st.getLocked(id)
	if s == nil {
		st.mu.Unlock()
		return SeatView{}, fmt.Errorf("%w %s", ErrUnknownSeat, id)
	}
	s.Stopped, s.Fails, s.RetryAt = false, 0, time.Time{}
	delete(st.errs, id)
	delete(st.deferred, id)
	err := st.saveLocked()
	seat, running := *s, st.run[id] != nil
	pend := make([]string, 0, len(s.Pending))
	for _, p := range s.Pending {
		pend = append(pend, p.ID)
	}
	st.mu.Unlock()
	if err != nil {
		return SeatView{}, err
	}
	// The person decides: a message whose lease failed runs again.
	n.forgetSeatLeases(id, pend)
	if seat.Joined || n.Stopped() {
		// A seat added or resumed during the global pause keeps its place.
		// seatsDue starts its introduction (or pending work) after resume.
		n.changed("seats")
		return n.seatView(id)
	}
	switch {
	case running:
	case seat.SessionID == "":
		if !n.startSeatTurn(seat.ID, true, open) {
			return SeatView{}, fmt.Errorf("%w: the node is not running", ErrBadRequest)
		}
	case open && DeepLink(seat.Provider, seat.SessionID) != "":
		if err := openURL(context.Background(), DeepLink(seat.Provider, seat.SessionID)); err != nil {
			n.log.Warn("open seat session", "seat", id, "err", err)
		}
	}
	n.changed("seats")
	return n.seatView(id)
}

// ResumeSeat is StartSeat by the owner's own hand: the seat's asks paused past
// the hop limit run too.
func (n *Node) ResumeSeat(id string, open bool) (SeatView, error) {
	n.releasePaused([]string{id}, func(Message) bool { return true })
	return n.StartSeat(id, open)
}

// releasePaused lets the asks of seats paused past the hop limit (seatPaused)
// run, those of accepts: they stay pending, each marked for good
// (SeatPending.Released).
func (n *Node) releasePaused(seats []string, of func(Message) bool) {
	st := n.seats
	released := 0
	var err error
	st.mu.Lock()
	for _, id := range seats {
		s := st.getLocked(id)
		if s == nil {
			continue
		}
		s.Pending = slices.Clone(s.Pending)
		for i, p := range s.Pending {
			if r, ok := n.chats.message(p.ID); ok && n.seatPaused(p, r.Message) && of(r.Message) {
				s.Pending[i].Released = true
				released++
			}
		}
	}
	if released > 0 {
		err = st.saveLocked()
	}
	st.mu.Unlock()
	if err != nil {
		n.log.Warn("save seats; saved again later", "err", err)
	}
	if released > 0 {
		n.log.Info("a person released asks past the hop limit", "seats", seats, "messages", released)
		n.changed("seats")
		n.changed("messages")
	}
}

// StopSeat stops seat id: its running turn ends, its messages wait (StartSeat).
func (n *Node) StopSeat(id string) (SeatView, error) {
	st := n.seats
	st.mu.Lock()
	s := st.getLocked(id)
	if s == nil {
		st.mu.Unlock()
		return SeatView{}, fmt.Errorf("%w %s", ErrUnknownSeat, id)
	}
	s.Stopped = true
	if cancel := st.run[id]; cancel != nil {
		cancel()
	}
	err := st.saveLocked()
	st.mu.Unlock()
	if err != nil {
		return SeatView{}, err
	}
	n.changed("seats")
	return n.seatView(id)
}

// RemoveSeat stops seat id and forgets it; its session is archived in the
// agent's desktop app (archiveSeatSessions: a person can unarchive it there).
// Its messages not answered yet go back to the node's sessions (releaseSeat).
func (n *Node) RemoveSeat(id string) error {
	st := n.seats
	st.mu.Lock()
	i := slices.IndexFunc(st.seats, func(s *Seat) bool { return s.ID == id })
	if i < 0 {
		st.mu.Unlock()
		return fmt.Errorf("%w %s", ErrUnknownSeat, id)
	}
	if cancel := st.run[id]; cancel != nil {
		cancel()
	}
	gone := *st.seats[i]
	pend := st.seats[i].Pending
	left := false
	for _, p := range pend { // before the queue goes: a crash in between loses no status
		left = n.noteSeatLeft(p.ID, id, gone.Label) || left
	}
	st.seats = slices.Concat(st.seats[:i], st.seats[i+1:])
	st.forgetLocked(&gone)
	err := st.saveLocked()
	st.mu.Unlock()
	if left {
		n.changed("messages")
	}
	n.releaseSeat(id, pend)
	n.archiveSeatSessions([]Seat{gone})
	n.changed("seats")
	return err
}

// forgetLocked drops what the store keeps beside removed seat s (nil: none), but
// for its label (left).
func (st *seatStore) forgetLocked(s *Seat) {
	if s == nil {
		return
	}
	st.left[s.ID] = s.Label
	delete(st.errs, s.ID)
	delete(st.reword, s.ID)
	delete(st.busy, s.ID)
	delete(st.deferred, s.ID)
	delete(st.ran, s.ID)
	delete(st.evicted, s.ID)
	delete(st.pauseLogged, s.ID)
	for k := range st.marks {
		if strings.HasPrefix(k, s.ID+"/") {
			delete(st.marks, k)
		}
	}
}

// ThreadArchiver archives an agent's sessions in its desktop app
// (DesktopLauncher: Codex threads).
type ThreadArchiver interface {
	ArchiveSessions(ctx context.Context, provider string, ids []string, claim ArchiveClaim) error
}

const (
	// archiveTurnWait bounds the wait for a closed seat's turn to end before
	// its session is archived (the turn's app-server still writes it).
	archiveTurnWait = 30 * time.Second
	// archiveTimeout bounds one archival.
	archiveTimeout = 3 * time.Minute
)

// SetSeated sets what reports whether a seat of any node of the app has a
// session, or may have it: such a thread is not archived with a seat of this
// one. Set it before Serve or Run.
func (n *Node) SetSeated(f func(session string) bool) { n.seated = f }

// SetArchiveClaim sets how the app keeps a thread from being joined, in any of
// its nodes, while this one archives it, and how a seat's turn waits until its
// thread is not being archived or deleted, and takes it. Set it before Serve or
// Run.
func (n *Node) SetArchiveClaim(f ArchiveClaim, wait func(ctx context.Context, id string) (release func(), err error)) {
	n.claim, n.claimWait = f, wait
}

// archiveJob is one archival: the Codex threads ids of closed seats of.
type archiveJob struct{ of, ids []string }

// archiveQueue holds the archivals archiveLoop has not finished; pending
// counts them (queued or running).
type archiveQueue struct {
	mu      sync.Mutex
	jobs    []archiveJob
	pending int
	wake    chan struct{}
}

func (q *archiveQueue) wakeLocked() chan struct{} {
	if q.wake == nil {
		q.wake = make(chan struct{}, 1)
	}
	return q.wake
}

// archiveSeatSessions queues the archival of the Codex threads of seats that
// leave this node (RemoveSeat, Leave): nothing resumes them any more, so they
// would only pile up in the Codex app's sidebar. archiveLoop runs it. A Claude
// session is left as it is, so is a joined one, the person's own; with a launcher that archives nothing, nothing is
// queued.
func (n *Node) archiveSeatSessions(seats []Seat) {
	if _, ok := n.launcher.(ThreadArchiver); !ok {
		return
	}
	var job archiveJob
	for _, s := range seats {
		if s.Provider == ProviderCodex && s.SessionID != "" && !s.Joined {
			job.ids = append(job.ids, s.SessionID)
			job.of = append(job.of, s.ID)
		}
	}
	if len(job.ids) == 0 {
		return
	}
	q := &n.arch
	q.mu.Lock()
	q.jobs = append(q.jobs, job)
	q.pending++
	wake := q.wakeLocked()
	q.mu.Unlock()
	select {
	case wake <- struct{}{}:
	default:
	}
}

// archiveLoop runs the queued archivals while the node runs, and those queued
// by its stop (a leaving node stops right after Leave) once ctx ends. Each
// waits for its seats' turns to end first (their app-server still writes the
// thread), at most archiveTurnWait. Best effort: a failure is logged; what a
// node that does not run queued is left to the app's orphan sweep.
func (n *Node) archiveLoop(ctx context.Context, ta ThreadArchiver) {
	q := &n.arch
	q.mu.Lock()
	wake := q.wakeLocked()
	q.mu.Unlock()
	for {
		select {
		case <-ctx.Done():
			n.runArchives(ctx, ta)
			return
		case <-wake:
			n.runArchives(ctx, ta)
		}
	}
}

func (n *Node) runArchives(ctx context.Context, ta ThreadArchiver) {
	q := &n.arch
	for {
		q.mu.Lock()
		if len(q.jobs) == 0 {
			q.mu.Unlock()
			return
		}
		job := q.jobs[0]
		q.jobs = q.jobs[1:]
		q.mu.Unlock()
		n.waitTurnsOf(job.of, archiveTurnWait)
		// A person may have joined with a closed seat's thread meanwhile, and
		// another project's seat may have the same one.
		job.ids = slices.DeleteFunc(job.ids, func(id string) bool { return n.JoinedSeat(id) != "" || n.seated != nil && n.seated(id) })
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), archiveTimeout)
		var err error
		var taken []string // the agent's program takes a while to start: asked again for each (ArchiveClaim)
		if len(job.ids) > 0 {
			err = ta.ArchiveSessions(actx, ProviderCodex, job.ids, func(id string) (func(), bool) {
				release, ok := func() {}, n.JoinedSeat(id) == ""
				if ok && n.claim != nil {
					release, ok = n.claim(id)
				}
				if ok {
					taken = append(taken, id)
				}
				return release, ok
			})
		}
		cancel()
		switch {
		case errors.Is(err, ErrNoAgent):
		case err != nil:
			n.log.Warn("archive closed seats' Codex threads", "seats", job.of, "threads", job.ids, "err", err)
		case len(taken) > 0:
			n.log.Info("archived closed seats' Codex threads", "seats", job.of, "threads", taken)
		}
		q.mu.Lock()
		q.pending--
		q.mu.Unlock()
	}
}

// waitTurnsOf waits up to d until no turn of seats runs.
func (n *Node) waitTurnsOf(seats []string, d time.Duration) {
	st := n.seats
	for deadline := time.Now().Add(d); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		st.mu.Lock()
		running := slices.ContainsFunc(seats, func(id string) bool { return st.run[id] != nil })
		st.mu.Unlock()
		if !running {
			return
		}
	}
}

// seatList is a copy of the node's seats.
func (n *Node) seatList() []Seat {
	st := n.seats
	st.mu.Lock()
	defer st.mu.Unlock()
	out := make([]Seat, 0, len(st.seats))
	for _, s := range st.seats {
		out = append(out, *s)
	}
	return out
}

// SeatSessions are the sessions of the node's seats (they are resumed: kept
// by the orphan sweep, ArchiveOrphanSessions).
func (n *Node) SeatSessions() []string {
	var out []string
	for _, s := range n.seatList() {
		if s.SessionID != "" {
			out = append(out, s.SessionID)
		}
	}
	return out
}

// StoredManagedSession reports whether session sid is, in the seats kept in data
// folder dir of a node that does not run, one the node runs itself once it does;
// an error: nobody can tell.
func StoredManagedSession(dir, sid string) (bool, error) {
	path := filepath.Join(dir, "seats.json")
	var seats []Seat
	err := readJSON(path, &seats)
	if errors.Is(err, os.ErrNotExist) {
		if _, bad := os.Stat(path + ".bad"); errors.Is(bad, os.ErrNotExist) {
			return false, nil // it never had a seat; else a corrupt file was moved aside (readRecord)
		}
	}
	return slices.ContainsFunc(seats, func(s Seat) bool { return s.SessionID == sid && !s.Joined }), err
}

// WaitArchives waits up to d until no archival of closed seats' sessions is
// queued or running (tests); it reports false when one still is.
func (n *Node) WaitArchives(d time.Duration) bool {
	for deadline := time.Now().Add(d); ; time.Sleep(10 * time.Millisecond) {
		n.arch.mu.Lock()
		pending := n.arch.pending
		n.arch.mu.Unlock()
		if pending == 0 {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}

// releaseSeat hands the messages pend of removed seat back to normal routing:
// a peer's message assigned to it is unread again for the node's sessions,
// and its leases of the seat go (a running turn ends with no record).
func (n *Node) releaseSeat(seat string, pend []SeatPending) {
	back := false
	for _, p := range pend {
		ok, err := n.chats.unassign(p.ID, "seat:"+seat)
		if err != nil {
			n.log.Warn("return a removed seat's message", "seat", seat, "id", p.ID, "err", err)
		}
		back = back || ok
		if err := n.leases.forget(leaseKey(seat, p.ID)); err != nil {
			n.log.Warn("save leases", "err", err)
		}
	}
	if len(pend) > 0 {
		n.log.Info("a removed seat's messages went back to the sessions", "seat", seat, "messages", len(pend))
		n.changed("leases")
	}
	if back {
		n.changed("messages")
	}
}

// dropSeats removes every seat of a project without seats (DisableSeats):
// seats left from before go, their messages back to the sessions.
func (n *Node) dropSeats() {
	st := n.seats
	st.mu.Lock()
	var ids []string
	for _, s := range st.seats {
		ids = append(ids, s.ID)
	}
	st.mu.Unlock()
	for _, id := range ids {
		if err := n.RemoveSeat(id); err != nil {
			n.log.Warn("remove a seat of a project without seats", "seat", id, "err", err)
		}
	}
}

// WaitSeatTurns waits up to d until no turn of a seat runs (RemoveSeat and
// StopSeat cancel them; a turn ends once its agent process exits). It reports
// false when one still runs.
func (n *Node) WaitSeatTurns(d time.Duration) bool {
	st := n.seats
	for deadline := time.Now().Add(d); ; time.Sleep(20 * time.Millisecond) {
		st.mu.Lock()
		running := len(st.run)
		st.mu.Unlock()
		if running == 0 {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}

func (n *Node) seatView(id string) (SeatView, error) {
	for _, v := range n.Seats() {
		if v.ID == id {
			return v, nil
		}
	}
	return SeatView{}, fmt.Errorf("%w %s", ErrUnknownSeat, id)
}

// ErrSeatSetup: a seat's setup turn tried to post.
var ErrSeatSetup = errors.New("a seat's setup turn posts nothing")

// senderAgent is who sends req on this node: its seat (req.Seat, else the
// seat of req.SessionID) and provider; nil for a person or an unknown session.
// A seat in its setup turn may not send (ErrSeatSetup).
func (n *Node) senderAgent(req SendRequest) (*AgentRef, error) {
	if req.AuthorKind == AuthorHuman {
		return nil, nil
	}
	st := n.seats
	st.mu.Lock()
	var s *Seat
	if req.Seat != "" {
		if s = st.getLocked(req.Seat); s == nil {
			st.mu.Unlock()
			return nil, fmt.Errorf("%w %s", ErrUnknownSeat, req.Seat)
		}
	} else {
		s = st.bySessionLocked(req.SessionID)
	}
	var ref *AgentRef
	if s != nil && s.Joined && req.Seat == "" && req.AgentID != "" {
		s = nil // a subagent of the open session, not the session: its reply is not the seat's
	}
	open := "" // the open session of a joined seat
	if s != nil {
		if s.Joined {
			open = s.SessionID
		}
		if st.quiet[s.ID] {
			st.mu.Unlock()
			return nil, fmt.Errorf("%w: %w (%s)", ErrBadRequest, ErrSeatSetup, s.Label)
		}
		ran := st.ran[s.ID]
		ref = &AgentRef{Seat: s.ID, Label: s.Label, Provider: s.Provider, Model: ran.Model, Effort: ran.Effort}
	}
	st.mu.Unlock()
	if open != "" {
		ref.Model, ref.Effort = n.sessionModel(open)
	}
	if ref != nil || req.SessionID == "" {
		return ref, nil
	}
	n.sess.mu.Lock()
	defer n.sess.mu.Unlock()
	if ss := n.sess.sessions[req.SessionID]; ss != nil && ss.live(time.Now()) {
		return &AgentRef{Provider: ss.Provider}, nil
	}
	return nil, nil
}

// senderSeat is the seat that never gets the messages of req, by agent
// (senderAgent): the sender's own, or the joined one of a subagent's session.
func (n *Node) senderSeat(req SendRequest, agent *AgentRef) string {
	switch {
	case agent == nil:
		return ""
	case agent.Seat != "":
		return agent.Seat
	}
	return n.JoinedSeat(req.SessionID)
}

// resolveSeats maps names (seat ids or labels, also comma-separated; "all"
// for every seat) to seat ids, leaving out except (the sender's own seat).
func (n *Node) resolveSeats(names []string, except string) ([]string, error) {
	st := n.seats
	st.mu.Lock()
	defer st.mu.Unlock()
	var out []string
	for _, name := range splitNames(names) {
		name = strings.TrimPrefix(name, "@")
		if strings.EqualFold(name, "all") || name == "*" {
			for _, s := range st.seats {
				out = append(out, s.ID)
			}
			continue
		}
		i := slices.IndexFunc(st.seats, func(s *Seat) bool { return s.ID == name || strings.EqualFold(s.Label, name) })
		if i < 0 {
			return nil, fmt.Errorf("%w: %w %q", ErrBadRequest, ErrUnknownSeat, name)
		}
		out = append(out, st.seats[i].ID)
	}
	out = slices.DeleteFunc(out, func(id string) bool { return id == except })
	slices.Sort(out)
	return slices.Compact(out), nil
}

// DiscussSeat picks the seat of provider that req, a message without a reply
// to be sent in chat (discuss), asks: never the sender's own seat (the node
// drops it from AskSeats, resolveSeats), and within the hop limit never one
// whose running turn is in the same automatic chain (inheritChain): that turn
// waits upstream for this very answer, so asking it would wait until the
// timeout. "" when none fits: the caller adds a seat. Past the hop limit the
// message waits for a person (no seat answers it automatically), so any other
// seat of provider may keep it. A joined seat comes first (joinedForLocked).
func (n *Node) DiscussSeat(provider, chat string, req SendRequest) (string, error) {
	agent, err := n.senderAgent(req)
	if err != nil {
		return "", err
	}
	m := Message{AuthorKind: req.AuthorKind, Agent: agent}
	if c, ok := n.chats.get(chat); ok {
		n.inheritChain(c, &m)
	}
	held := n.overDepth(m)
	sender := n.senderSeat(req, agent)
	st := n.seats
	st.mu.Lock()
	defer st.mu.Unlock()
	if id, err := n.joinedForLocked(provider, sender, held); id != "" || err != nil {
		return id, err
	}
	for _, s := range st.seats {
		if s.Joined || s.Provider != provider || s.ID == sender {
			continue
		}
		if !held && m.RootID != "" && st.run[s.ID] != nil && inChain(st.handling[s.ID], m.RootID) {
			continue
		}
		return s.ID, nil
	}
	return "", nil
}

// SeatAskState is why seat does not answer pending message id by itself:
// Error is its last failed turn's, RetryAt when it tries again; Stuck when it
// does not try again before deadline (a person decides: its tries are spent,
// the message's lease failed, or the retry comes later).
type SeatAskState struct {
	Error   string
	RetryAt time.Time
	Stuck   bool
}

// SeatAsk reports the state of seat's pending message id (SeatAskState); the
// zero state while the seat may still answer it before deadline.
func (n *Node) SeatAsk(seat, id string, deadline time.Time) SeatAskState {
	l, _ := n.leases.get(leaseKey(seat, id))
	failed := l.Failed
	st := n.seats
	st.mu.Lock()
	defer st.mu.Unlock()
	s := st.getLocked(seat)
	if s == nil || st.run[s.ID] != nil || s.RetryAt.IsZero() && !failed && !s.needsHuman() {
		return SeatAskState{}
	}
	// A later hook can read a failed ask while the lease stays failed.
	if !slices.ContainsFunc(s.Pending, func(p SeatPending) bool { return p.ID == id }) {
		return SeatAskState{}
	}
	out := SeatAskState{Error: st.errs[s.ID]}
	if s.Joined {
		out.Error = "the open session never took the message"
	}
	if !s.needsHuman() && !s.Stopped && !failed { // a stopped seat or a failed lease is not tried again
		out.RetryAt = s.RetryAt
	}
	// A turn that gave no reply (ErrNoReply) is told at once: its retry may
	// give none either. Not to an ask that still waits for a turn of its own.
	out.Stuck = failed || s.needsHuman() || s.RetryAt.After(deadline) || usageLimited(out.Error) ||
		(l.Reason == reasonNoReply && strings.Contains(out.Error, ErrNoReply.Error()))
	return out
}

// usageLimited reports a provider's usage or quota limit in a turn's error
// ("You've hit your usage limit … try again at …"): its retries within minutes
// fail the same way.
func usageLimited(msg string) bool {
	msg = strings.ToLower(msg)
	return strings.Contains(msg, "usage limit") || strings.Contains(msg, "quota")
}

// seatTo is a seat a message goes to: asked, else informed.
type seatTo struct {
	seat string
	ask  bool
}

// repliedSeat is the seat of this node that wrote the message id, "" for none.
func (n *Node) repliedSeat(id string) string {
	if id == "" {
		return ""
	}
	if r, ok := n.chats.message(id); ok && r.Message.From == n.cfg.Node && r.Message.Agent != nil {
		return r.Message.Agent.Seat
	}
	return ""
}

// deliverToSeats hands m, just sent by this node, to the seats it is for: the
// asked ones (m.AskSeats), and the author seat of the message m replies to
// (informed; asked when a person replies, see SendRequest). An error means
// the seats' queue is not saved yet (seatsDue saves it again).
func (n *Node) deliverToSeats(m Message, sender string) error {
	var list []seatTo
	for _, id := range m.AskSeats {
		list = append(list, seatTo{id, true})
	}
	// A seat's reply to a question its asking seat stopped waiting for
	// (AbandonAsk) stays in history only.
	abandoned := m.Agent != nil && m.Agent.Seat != "" && n.chats.abandoned(m.ReplyTo)
	if s := n.repliedSeat(m.ReplyTo); s != "" && s != sender && !slices.Contains(m.AskSeats, s) && !abandoned {
		list = append(list, seatTo{s, false})
	}
	if r, ok := n.chats.message(m.ReplyTo); ok && m.AuthorKind == AuthorHuman {
		// A person's own message starts a new chain: the one it answers in is its parent's.
		root := chainRoot(r.Message)
		var to []string
		for _, t := range list {
			if t.ask {
				to = append(to, t.seat)
			}
		}
		if len(to) > 0 {
			n.releasePaused(to, func(p Message) bool { return p.ChatID == m.ChatID && chainRoot(p) == root })
		}
	}
	_, err := n.queueSeats(m.ID, list)
	return err
}

// seatsForIncoming hands m, a new message from a peer, to the seat whose
// message it replies to: asked when it asks this node or a person wrote it,
// else informed. It returns that seat ("" for none). The seat answers it
// alone: pending for it, neither the worker (ClaimRun) nor another session
// (claimLocked) takes it, and once stored it is assigned to it
// (assignToSeat). A peer's AskSeats name its own seats, never this node's.
func (n *Node) seatsForIncoming(m Message) string {
	seat := n.repliedSeat(m.ReplyTo)
	if seat == "" || m.Kind != "" {
		return ""
	}
	if isSeatReply(m, m.ReplyTo) && n.chats.abandoned(m.ReplyTo) {
		return "" // the asking seat stopped waiting (AbandonAsk): history only
	}
	queued, err := n.queueSeats(m.ID, []seatTo{{seat, m.AuthorKind == AuthorHuman || m.Asks(n.cfg.Node)}})
	if err != nil {
		n.log.Warn("save seats; saved again later", "id", m.ID, "err", err)
	}
	if !queued {
		return ""
	}
	return seat
}

// unqueueSeat takes message id back from the pending messages of seat ("":
// none): seatsForIncoming queued it but storing it failed.
func (n *Node) unqueueSeat(seat, id string) {
	if seat == "" {
		return
	}
	st := n.seats
	st.mu.Lock()
	var err error
	if s := st.getLocked(seat); s != nil {
		s.Pending = slices.DeleteFunc(s.Pending, func(p SeatPending) bool { return p.ID == id })
		err = st.saveLocked()
	}
	st.mu.Unlock()
	if err != nil {
		n.log.Warn("save seats; saved again later", "err", err)
	}
	n.changed("seats")
}

// seatHas reports whether message id is pending for a seat of this node.
func (n *Node) seatHas(id string) bool {
	st := n.seats
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, s := range st.seats {
		if slices.ContainsFunc(s.Pending, func(p SeatPending) bool { return p.ID == id }) {
			return true
		}
	}
	return false
}

// assignToSeat assigns stored message m to seat (seatsForIncoming; "" does
// nothing): read for this node's other sessions, its author told it is read.
func (n *Node) assignToSeat(m Message, seat string) {
	if seat == "" {
		return
	}
	ok, wasUnread, err := n.chats.claim(m.ID, "seat:"+seat)
	if err != nil {
		n.log.Warn("assign a message to its seat", "id", m.ID, "seat", seat, "err", err)
		return
	}
	if ok && wasUnread {
		n.sendReceipts(map[string][]string{m.From: {m.ID}}, StateRead)
		n.changed("messages")
	}
}

// queueSeats adds message id to the pending messages of the seats of list
// and saves them. queued reports whether any seat has it now; err that the
// save failed (the queue stays in memory and seatsDue saves it again).
func (n *Node) queueSeats(id string, list []seatTo) (queued bool, err error) {
	if len(list) == 0 || n.cfg.DisableSeats {
		return false, nil
	}
	now := time.Now().UTC()
	st := n.seats
	var again []string // seats that get id once more: its failure is forgotten
	left := false
	st.mu.Lock()
	for _, t := range list {
		s := st.getLocked(t.seat)
		if s == nil {
			if label := st.left[t.seat]; label != "" {
				left = n.noteSeatLeft(id, t.seat, label) || left
			}
			continue
		}
		queued = true
		if slices.ContainsFunc(s.Pending, func(p SeatPending) bool { return p.ID == id }) {
			again = append(again, s.ID)
			continue
		}
		s.Pending = append(s.Pending, SeatPending{ID: id, Ask: t.ask, At: now})
		s.Fails, s.RetryAt = 0, time.Time{} // a new message: a failed seat runs again
	}
	if queued {
		err = st.saveLocked()
	}
	st.mu.Unlock()
	for _, s := range again {
		n.forgetSeatLeases(s, []string{id})
	}
	if queued {
		n.changed("seats")
	}
	if left {
		n.changed("messages")
	}
	return queued, err
}

// seatPaused reports whether a seat's pending message waits for a person: it
// asks, past the hop limit (Autonomy.MaxDepth), and
// no person released it (releasePaused).
func (n *Node) seatPaused(p SeatPending, m Message) bool {
	return p.Ask && !p.Released && n.overDepth(m)
}

// chainRoot is the first message of m's automatic chain.
func chainRoot(m Message) string { return cmp.Or(m.RootID, m.ID) }

// seatUnread is the unread messages of the seat of live session sid (as
// unreadFor lists them): the ones its wake prompt carries apart (woken).
func (n *Node) seatUnread(sid string, filter bool, area string, actionable bool) (msgs, woken []UnreadMessage) {
	if n.cfg.DisableSeats {
		return nil, nil
	}
	st := n.seats
	st.mu.Lock()
	s := st.bySessionLocked(sid)
	if s == nil || s.Stopped {
		st.mu.Unlock()
		return nil, nil
	}
	seat, pend, running := s.ID, slices.Clone(s.Pending), st.run[s.ID] != nil && !st.queued[s.ID]
	st.mu.Unlock()
	for _, p := range pend {
		um, chatArea, ok := n.seatMessage(seat, p)
		if !ok || (filter && n.localArea(chatArea) != area) || (um.Paused && (actionable || p.Shown)) {
			continue
		}
		if running && um.AsksYou {
			continue // it gets a turn and an answer of its own (seatBatch)
		}
		token, woke, turn := st.held(seat, p.ID)
		switch {
		case turn:
			continue // the node's turn of the seat has it
		case woke && !pointerToken(token): // a pointer's prompt has no message: listed
			um.WakeToken = token
			woken = append(woken, um)
			continue
		}
		msgs = append(msgs, um)
	}
	n.attachChainContext(seat, msgs)
	return msgs, woken
}

// seatMessage is pending message p of seat as its session reads it (an
// UnreadMessage for it alone), with the area of its chat.
func (n *Node) seatMessage(seat string, p SeatPending) (UnreadMessage, string, bool) {
	rec, ok := n.chats.message(p.ID)
	if !ok {
		return UnreadMessage{}, "", false
	}
	c, ok := n.chats.get(rec.Message.ChatID)
	if !ok {
		return UnreadMessage{}, "", false
	}
	um := UnreadMessage{ChatMessage: n.chatMessage(c, rec), ReceivedAt: p.At, ForSeat: seat}
	um.Direction, um.Unread, um.OwnHuman, um.Delivery, um.SeatDelivery = "in", true, false, nil, nil
	if um.Paused = n.seatPaused(p, rec.Message); um.Paused {
		um.HopLimit = n.maxDepth()
	}
	um.AsksYou = p.Ask && !um.Paused
	um.SeatLabels, um.AskSeatLabels = n.seatMessageLabels(rec)
	n.materialize(&um.Message, c.Area)
	return um, c.Area, true
}

// seatMessageLabels returns sorted labels of all current seats in this node
// (omitted when there are none) and the resolved labels for rec's AskSeats
// (active seats -> left seats -> SeatRead -> SeatLeft -> raw id).
func (n *Node) seatMessageLabels(rec chatRecord) (labels, asked []string) {
	st := n.seats
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.seats) > 0 {
		labels = make([]string, 0, len(st.seats))
		for _, s := range st.seats {
			labels = append(labels, s.Label)
		}
		slices.Sort(labels)
	}
	if len(rec.Message.AskSeats) > 0 {
		asked = make([]string, 0, len(rec.Message.AskSeats))
		for _, id := range rec.Message.AskSeats {
			label := ""
			if s := st.getLocked(id); s != nil {
				label = s.Label
			}
			label = cmp.Or(label, st.left[id], rec.SeatRead[id], rec.SeatLeft[id], id)
			asked = append(asked, label)
		}
	}
	return labels, asked
}

// messageChainRoot returns the chain root of m, resolving a reply whose RootID
// is unset or equals m.ID (e.g. a person's reply in a chain) through its parent.
func (n *Node) messageChainRoot(m Message) string {
	if m.RootID != "" && m.RootID != m.ID {
		return m.RootID
	}
	if m.ReplyTo != "" {
		if p, ok := n.chats.message(m.ReplyTo); ok {
			return chainRoot(p.Message)
		}
		return m.ReplyTo
	}
	return m.RootID
}

// contextAuthor is the short author name for a chain context excerpt.
func (n *Node) contextAuthor(m Message) string {
	if m.From == n.cfg.Node && m.Agent != nil {
		return cmp.Or(m.Agent.Label, ProviderName(m.Agent.Provider), m.From)
	}
	return AuthorName(m)
}

// attachChainContext populates ChainContext for each ask in msgs with prior
// chain turns that seat has not seen yet: not those in msgs itself, nor pending
// ones it has without a receipt (read while paused, in its wake's prompt or in
// its turn).
func (n *Node) attachChainContext(seat string, msgs []UnreadMessage) {
	if len(msgs) == 0 {
		return
	}
	has := make(map[string]bool, len(msgs))
	for _, m := range msgs {
		has[m.ID] = true
	}
	st := n.seats
	st.mu.Lock()
	var pend []SeatPending
	if s := st.getLocked(seat); s != nil {
		pend = slices.Clone(s.Pending)
	}
	st.mu.Unlock()
	for _, p := range pend {
		token, woke, turn := st.held(seat, p.ID)
		// A pointer's prompt names no message.
		if p.Shown || turn || woke && !pointerToken(token) {
			has[p.ID] = true
		}
	}
	for i := range msgs {
		msgs[i].ChainContext = n.seatChainContext(seat, msgs[i], has)
	}
}

// seatChainContext returns bounded prior messages from m's chain that seat has
// not seen yet (excluding own messages, those it has, SeatRead, LeaseAcked).
func (n *Node) seatChainContext(seat string, m UnreadMessage, has map[string]bool) []ChainExcerpt {
	if !m.AsksYou || (m.ReplyTo == "" && m.RootID == "") {
		return nil
	}
	root := n.messageChainRoot(m.Message)
	if root == "" || root == m.ID {
		return nil
	}
	prior := n.chats.chainPrior(m.ChatID, root, m.Seq)
	var unseen []chatRecord
	for _, r := range prior {
		if r.Message.From == n.cfg.Node && r.Message.Agent != nil && r.Message.Agent.Seat == seat {
			continue
		}
		if has[r.Message.ID] {
			continue
		}
		if _, read := r.SeatRead[seat]; read {
			continue
		}
		if l, ok := n.leases.get(leaseKey(seat, r.Message.ID)); ok && l.State == LeaseAcked {
			continue
		}
		unseen = append(unseen, r)
	}
	if len(unseen) == 0 {
		return nil
	}
	if len(unseen) > ContextMaxMsgs {
		unseen = append([]chatRecord{unseen[0]}, unseen[len(unseen)-(ContextMaxMsgs-1):]...)
	}
	out := make([]ChainExcerpt, 0, len(unseen))
	for _, r := range unseen {
		out = append(out, ChainExcerpt{
			ID:     r.Message.ID,
			Author: n.contextAuthor(r.Message),
			Text:   collapseContextText(BodyText(r.Message.Body, r.Message.Attachments), ContextMaxLine),
		})
	}
	return fitContextBudget(out, ContextBudget)
}

// held reports whether message id of seat is held by the wake of its session
// (woke, with the wake's token, while it holds: inboxWakeGrace) or by the
// node's turn of it (turn).
func (st *seatStore) held(seat, id string) (token string, woke, turn bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	m, ok := st.marks[seatKey(seat, id)]
	switch {
	case !ok:
	case m.kind == holdTurn:
		return "", false, true
	case m.wake() && m.holds(time.Now(), true):
		return m.token, true, false
	}
	return "", false, false
}

// seatClaim is claimLocked for a message pending for the seat of session:
// handled is false when it is none; granted like claimLocked (a wake never
// takes what a hook claimed, a hook never what a wake holds).
func (n *Node) seatClaim(session, id string, wake bool, token string) (handled, granted bool) {
	if n.cfg.DisableSeats {
		return false, false
	}
	st := n.seats
	st.mu.Lock()
	defer st.mu.Unlock()
	s := st.bySessionLocked(session)
	if s == nil || s.Stopped || !slices.ContainsFunc(s.Pending, func(p SeatPending) bool { return p.ID == id }) {
		return false, false
	}
	if st.quiet[s.ID] {
		// Its setup turn posts nothing (senderAgent): the message waits for
		// the seat's next turn instead of a hook delivering it now.
		return true, false
	}
	k := seatKey(s.ID, id)
	// The node's turn or a wake prompt has it, or a hook is delivering it
	// (then a wake does not take it too).
	now := time.Now()
	if m, ok := st.marks[k]; ok && m.holds(now, true) && (m.kind != holdHook || wake) {
		switch {
		case !wake && m.kind == holdWake && pointerToken(m.token):
			// A pointer wake has no message in its prompt: the hook, or the
			// session's fetch, delivers it.
		case !wake || m.kind != holdWake || token == "" || m.token != token:
			// But the wake that has it, kept alive by its owner (the same token).
			return true, false
		}
	}
	kind := holdHook
	if wake {
		kind = holdWake
	}
	st.marks[k] = hold{kind: kind, token: token, at: now}
	return true, true
}

// seatSameWake reports whether the wake that carries token holds message id
// for session's seat (lapsed or not): seatClaim with that token again renews
// it.
func (n *Node) seatSameWake(session, id, token string) bool {
	if n.cfg.DisableSeats || token == "" {
		return false
	}
	st := n.seats
	st.mu.Lock()
	defer st.mu.Unlock()
	s := st.bySessionLocked(session)
	if s == nil {
		return false
	}
	m, ok := st.marks[seatKey(s.ID, id)]
	return ok && m.kind == holdWake && m.token == token
}

// seatPendingFor is the seat of session when message id is pending for it
// (seatClaim handles it then), else "".
func (n *Node) seatPendingFor(session, id string) string {
	if n.cfg.DisableSeats {
		return ""
	}
	st := n.seats
	st.mu.Lock()
	defer st.mu.Unlock()
	s := st.bySessionLocked(session)
	if s == nil || s.Stopped || !slices.ContainsFunc(s.Pending, func(p SeatPending) bool { return p.ID == id }) {
		return ""
	}
	return s.ID
}

// seatOfSession is the seat bound to session, or "".
func (n *Node) seatOfSession(session string) string {
	st := n.seats
	st.mu.Lock()
	defer st.mu.Unlock()
	if s := st.bySessionLocked(session); s != nil {
		return s.ID
	}
	return ""
}

// seatUnclaim drops the claims of the seat of session on ids (a failed wake).
func (n *Node) seatUnclaim(session string, ids []string) {
	st := n.seats
	st.mu.Lock()
	defer st.mu.Unlock()
	if s := st.bySessionLocked(session); s != nil {
		for _, id := range ids {
			if k := seatKey(s.ID, id); st.marks[k].kind != holdTurn {
				delete(st.marks, k)
			}
		}
	}
}

// seatAck acknowledges ids for the seat of session (or seat, when set): they
// leave its pending messages, their receipts written and their leases acked
// first: out of the queue means delivered for every reader (dropReadPending
// makes good a crash in between). It returns the ones that did. An ask the
// session read while it is paused stays: nobody answered it (Shown), and one
// shown as paused (paused) that a person released before this ack stays
// pending for an actionable delivery.
func (n *Node) seatAck(session, seat string, ids, paused []string) map[string]bool {
	st := n.seats
	st.mu.Lock()
	var s *Seat
	if seat != "" {
		s = st.getLocked(seat)
	} else {
		s = st.bySessionLocked(session)
	}
	if s == nil {
		st.mu.Unlock()
		return nil
	}
	done := map[string]bool{}
	shown := false
	s.Pending = slices.Clone(s.Pending)
	for i, p := range s.Pending {
		if !slices.Contains(ids, p.ID) {
			continue
		}
		k := seatKey(s.ID, p.ID)
		if r, ok := n.chats.message(p.ID); session != "" && ok && !n.chats.seatReplied(n.cfg.Node, s.ID, p.ID) {
			isPaused := n.seatPaused(p, r.Message)
			if isPaused || (p.Ask && slices.Contains(paused, p.ID)) {
				if isPaused {
					s.Pending[i].Shown, shown = true, true
				}
				if m, ok := st.marks[k]; ok && m.kind == holdHook {
					delete(st.marks, k)
				}
				if ferr := n.leases.forgetHook(leaseKey(s.ID, p.ID), session); ferr != nil {
					n.log.Warn("save leases", "err", ferr)
				}
				continue
			}
		}
		delete(st.marks, k)
		done[p.ID] = true
	}
	var err error
	noted := false
	if len(done) > 0 {
		noted = n.noteSeatRead(s.ID, s.Label, done)
		if lerr := n.leases.ack(s.ID, nil, done, time.Now()); lerr != nil {
			n.log.Warn("save leases", "err", lerr)
		}
		s.Pending = slices.DeleteFunc(s.Pending, func(p SeatPending) bool { return done[p.ID] })
	}
	if len(done) > 0 || shown {
		err = st.saveLocked()
	}
	st.mu.Unlock()
	if err != nil {
		n.log.Warn("save seats", "err", err)
	}
	if noted {
		n.changed("messages")
	}
	if len(done) > 0 {
		n.changed("seats")
	}
	return done
}

// seatsDue starts a turn of every seat that has messages to answer and no
// live session to take them (its hooks and wakes do then): not stopped, not
// running, not waiting to retry a failed turn or for a person, and its session
// not open in the agent's app (seatOccupied: SeatBusy, its hooks deliver). A
// joined seat never has one.
// It also saves a seats.json whose last save failed.
func (n *Node) seatsDue(ctx context.Context, now time.Time) {
	if n.cfg.DisableSeats {
		return
	}
	dl, ok := n.launcher.(DirectLauncher)
	if !ok {
		return
	}
	n.dropOrphanPending(now)
	live := n.sess.liveIDs(now)
	st := n.seats
	st.mu.Lock()
	if st.dirty {
		if err := st.saveLocked(); err != nil {
			n.log.Warn("save seats", "err", err)
		}
	}
	var due []Seat
	for _, s := range st.seats {
		if s.Joined || s.Stopped || st.deferred[s.ID] || st.run[s.ID] != nil || (len(s.Pending) == 0 && (s.SessionID != "" || s.Dormant)) || (s.SessionID != "" && live[s.SessionID]) ||
			s.needsHuman() || now.Before(s.RetryAt) {
			continue
		}
		c := *s
		c.Pending = slices.Clone(s.Pending)
		due = append(due, c)
	}
	st.mu.Unlock()
	if n.Stopped() {
		return // the owner's stop (autonomy.go)
	}
	for _, s := range due {
		ready := s.SessionID == "" && len(s.Pending) == 0
		paused := 0
		for _, p := range s.Pending {
			if l, _ := n.leases.get(leaseKey(s.ID, p.ID)); l.Failed {
				continue // a person decides
			}
			rec, ok := n.chats.message(p.ID)
			if !ok {
				continue
			}
			if n.seatPaused(p, rec.Message) {
				paused++
				continue
			}
			ready = true
			break
		}
		n.notePaused(s.ID, !ready && paused > 0, paused)
		if !ready {
			continue
		}
		busy := s.SessionID != "" && n.seatOccupied(s, now)
		st.mu.Lock()
		was := st.busy[s.ID]
		if busy {
			st.busy[s.ID] = true
		} else {
			delete(st.busy, s.ID)
		}
		st.mu.Unlock()
		if was != busy {
			n.changed("seats")
		}
		if busy {
			continue
		}
		if n.Stopped() {
			return
		}
		id, intro := s.ID, s.SessionID == ""
		n.wg.Go(func() { n.seatTurn(ctx, dl, id, intro, false) })
	}
}

// orphanGrace is how long a seat's pending message may lack its stored record
// before dropOrphanPending drops it: seatsForIncoming queues a message just
// before storing it.
const orphanGrace = time.Minute

// dropOrphanPending drops the pending messages of seats whose record is gone
// (never stored, or its chat removed) past orphanGrace: no turn, hook or wake
// could ever deliver them, and they would keep the seat waiting.
func (n *Node) dropOrphanPending(now time.Time) {
	st := n.seats
	st.mu.Lock()
	var old []string
	for _, s := range st.seats {
		for _, p := range s.Pending {
			if now.Sub(p.At) > orphanGrace {
				old = append(old, p.ID)
			}
		}
	}
	st.mu.Unlock()
	gone := map[string]bool{}
	for _, id := range old {
		if _, ok := n.chats.message(id); !ok {
			gone[id] = true
		}
	}
	if len(gone) == 0 {
		return
	}
	st.mu.Lock()
	for _, s := range st.seats {
		s.Pending = slices.DeleteFunc(s.Pending, func(p SeatPending) bool {
			if gone[p.ID] {
				n.log.Warn("seat message without its record dropped", "seat", s.ID, "id", p.ID)
				delete(st.marks, seatKey(s.ID, p.ID))
				return true
			}
			return false
		})
	}
	err := st.saveLocked()
	st.mu.Unlock()
	if err != nil {
		n.log.Warn("save seats; saved again later", "err", err)
	}
	n.changed("seats")
}

// notePaused logs once, when seat's messages start waiting for a person past
// the hop limit (paused of them), and forgets it when they stop waiting.
func (n *Node) notePaused(seat string, on bool, paused int) {
	st := n.seats
	st.mu.Lock()
	was := st.pauseLogged[seat]
	if on {
		st.pauseLogged[seat] = true
	} else {
		delete(st.pauseLogged, seat)
	}
	st.mu.Unlock()
	if on && !was {
		n.log.Info("seat paused: its messages are past the hop limit and wait for a person", "seat", seat,
			"paused", paused, "max_auto_depth", n.maxDepth())
		n.changed("seats")
	}
}

// startSeatTurn runs one turn of seat id in the background: its introduction
// first when intro, then its pending messages (as many as fit), resuming its
// session (a new one when it has none). It reports false when the node does
// not run or has no DirectLauncher.
func (n *Node) startSeatTurn(id string, intro, open bool) bool {
	if n.cfg.DisableSeats {
		return false
	}
	dl, ok := n.launcher.(DirectLauncher)
	if !ok {
		return false
	}
	return n.spawn(func(ctx context.Context) { n.seatTurn(ctx, dl, id, intro, open) })
}

// seatTurn runs one turn of seat id unless one runs already or the seat is
// gone or stopped; StopSeat and RemoveSeat end it. It reports whether a turn
// ran (false: nothing was claimed for it, so it spent no autonomous turn).
func (n *Node) seatTurn(ctx context.Context, dl DirectLauncher, id string, intro, open bool) bool {
	st := n.seats
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	st.mu.Lock()
	s := st.getLocked(id)
	// Nothing runs while the node's agents are stopped (SetStopped).
	if s == nil || s.Joined || s.Stopped || st.run[id] != nil || n.Stopped() {
		st.mu.Unlock()
		return false
	}
	st.run[id] = cancel
	st.mu.Unlock()
	n.changed("seats")
	defer func() {
		st.mu.Lock()
		delete(st.run, id)
		delete(st.queued, id)
		delete(st.quiet, id)
		delete(st.handling, id)
		delete(st.doing, id)
		st.mu.Unlock()
		n.changed("seats")
	}()
	// Past the gate's cap the turn waits for a slot, marked running (no
	// second turn of the seat starts) and queued; Stop or Remove ends the wait.
	if g := n.turnGate; g != nil {
		if !g.tryAcquire() {
			st.mu.Lock()
			st.queued[id] = true
			st.mu.Unlock()
			n.changed("seats")
			if !g.acquire(ctx) {
				return false
			}
			st.mu.Lock()
			delete(st.queued, id)
			st.mu.Unlock()
		}
		st.mu.Lock()
		st.gated[id] = true
		st.mu.Unlock()
		defer func() {
			// A slot lent while the turn waits for a discuss answer is not the
			// turn's any more (LendTurn).
			st.mu.Lock()
			lent := st.lent[id]
			delete(st.lent, id)
			delete(st.gated, id)
			st.mu.Unlock()
			if !lent {
				g.release()
			}
		}()
	}
	n.ackReplied(id)
	seat, ok := n.takeSeat(ctx, id)
	return ok && n.runSeatTurn(ctx, dl, seat, intro, open)
}

// takeSeat is seat id for its turn, marked running (st.run) by now: an archival
// or a deletion of its thread that began before ends first, and a later one sees
// the turn (ThreadUse). A deleted thread is no longer the seat's then.
func (n *Node) takeSeat(ctx context.Context, id string) (Seat, bool) {
	st := n.seats
	read := func() (Seat, bool) {
		st.mu.Lock()
		defer st.mu.Unlock()
		s := st.getLocked(id)
		if s == nil || s.Joined || s.Stopped {
			return Seat{}, false
		}
		seat := *s
		seat.Pending = slices.Clone(s.Pending)
		return seat, true
	}
	seat, ok := read()
	if !ok || n.claimWait == nil || len(seatThreads(seat)) == 0 {
		return seat, ok
	}
	release, err := n.claimWait(ctx, seat.SessionID)
	if err != nil {
		return Seat{}, false // stopped: its messages wait
	}
	defer release()
	if seat, ok = read(); ok {
		n.threads.setSeated(seatThreads(seat)...)
	}
	return seat, ok
}

// MaxParallelTurns is the default cap of TurnGate: the node turns of seats
// (headless agent processes) that run at once on this machine.
const MaxParallelTurns = 4

// TurnGate caps the seat turns that run at once across the nodes sharing it
// (SetTurnGate); a turn past the cap waits for a slot. A turn waiting for a
// discuss answer lends its slot (LendTurn), so a chain of seats asking each
// other never waits on its own slots; the slot it takes back when the cap is
// full is a debt the next release pays instead of freeing a slot.
type TurnGate struct {
	slots chan struct{}
	mu    sync.Mutex
	debt  int
}

// NewTurnGate is a gate of max slots (at least one).
func NewTurnGate(maxTurns int) *TurnGate {
	return &TurnGate{slots: make(chan struct{}, max(maxTurns, 1))}
}

func (g *TurnGate) tryAcquire() bool {
	select {
	case g.slots <- struct{}{}:
		return true
	default:
		return false
	}
}

// acquire waits for a slot; false when ctx ended first.
func (g *TurnGate) acquire(ctx context.Context) bool {
	select {
	case g.slots <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

// release frees the slot of a turn (or pays a debt): the slots in the gate
// plus the debt count the turns holding one, so a release never blocks.
func (g *TurnGate) release() {
	g.mu.Lock()
	if g.debt > 0 {
		g.debt--
		g.mu.Unlock()
		return
	}
	g.mu.Unlock()
	<-g.slots
}

// lend frees the slot of a turn that keeps running (restore takes it back).
func (g *TurnGate) lend() { g.release() }

// restore takes back a lent slot: a free one, else a debt (the cap is
// exceeded until the next release).
func (g *TurnGate) restore() {
	select {
	case g.slots <- struct{}{}:
	default:
		g.mu.Lock()
		g.debt++
		g.mu.Unlock()
	}
}

// LendTurn lends the TurnGate slot of seat's running node turn while the turn
// waits for a discuss answer: the seats it asks (and any they ask in turn)
// run even when the chain's waiting turns hold every slot. restore takes the
// slot back; it does nothing when nothing was lent or the turn ended since.
func (n *Node) LendTurn(seat string) (restore func()) {
	g := n.turnGate
	st := n.seats
	if g == nil || seat == "" {
		return func() {}
	}
	st.mu.Lock()
	ok := st.gated[seat] && !st.lent[seat]
	if ok {
		st.lent[seat] = true
		g.lend()
	}
	st.mu.Unlock()
	if !ok {
		return func() {}
	}
	return func() {
		st.mu.Lock()
		defer st.mu.Unlock()
		if st.lent[seat] {
			delete(st.lent, seat)
			g.restore()
		}
	}
}

// SetTurnGate shares gate g's cap with this node's seat turns (nil: no cap).
// It must be set before Run.
func (n *Node) SetTurnGate(g *TurnGate) { n.turnGate = g }

// claimTurn claims msgs of seat for the node's turn of it (a hook or wake of
// its session does not take them meanwhile), leaving out the ones no longer
// pending or held by a hook's claim or a wake. ok is false when the seat is
// gone or stopped (or ctx done): no turn starts. A turn of the introduction
// alone is quiet: the seat's sends are refused (senderAgent).
func (n *Node) claimTurn(ctx context.Context, seat string, msgs []UnreadMessage, intro bool) (out []UnreadMessage, ok bool) {
	st := n.seats
	st.mu.Lock()
	defer st.mu.Unlock()
	s := st.getLocked(seat)
	if s == nil || s.Stopped || ctx.Err() != nil {
		return nil, false
	}
	now := time.Now()
	for _, m := range msgs {
		if !slices.ContainsFunc(s.Pending, func(p SeatPending) bool { return p.ID == m.ID }) {
			continue
		}
		k := seatKey(seat, m.ID)
		if mk, held := st.marks[k]; held && mk.holds(now, true) {
			continue
		}
		st.marks[k] = hold{kind: holdTurn, at: now}
		out = append(out, m)
	}
	if intro && len(out) == 0 {
		st.quiet[seat] = true
	}
	return out, true
}

// endTurn records the end of the node's turn of seat: its messages msgs leave
// the turn's claim (acknowledged by the caller when it succeeded), and a
// failure (err, not a stop) counts toward seatRetry. The asks missing a reply
// go behind what waits now, and ahead of what comes later; their tries are
// bounded each by its lease (maxLeaseAttempts), not by the seat's failures.
func (n *Node) endTurn(seat string, msgs []UnreadMessage, missing []string, err error, stopped bool) {
	st := n.seats
	st.mu.Lock()
	for _, m := range msgs {
		if k := seatKey(seat, m.ID); st.marks[k].kind == holdTurn {
			delete(st.marks, k)
		}
	}
	if err != nil {
		st.errs[seat] = trimMsg(err.Error())
	} else {
		delete(st.errs, seat)
	}
	var serr error
	if s := st.getLocked(seat); s != nil {
		s.LastTurn = time.Now().UTC()
		for _, id := range missing {
			if i := slices.IndexFunc(s.Pending, func(p SeatPending) bool { return p.ID == id }); i >= 0 {
				p := s.Pending[i]
				s.Pending = append(slices.Delete(s.Pending, i, i+1), p)
			}
		}
		switch {
		case err == nil:
			s.Fails, s.RetryAt = 0, time.Time{}
		case len(missing) > 0: // the provider works; at most one ask per turn (seatBatch)
			l, _ := n.leases.get(leaseKey(seat, missing[0]))
			s.Fails, s.RetryAt = 0, time.Now().UTC().Add(seatRetry[min(max(l.Attempts, 1), len(seatRetry))-1])
		case !stopped:
			s.Fails++
			if !s.needsHuman() {
				s.RetryAt = time.Now().UTC().Add(seatRetry[s.Fails-1])
			} else {
				s.RetryAt = time.Time{}
			}
		}
		serr = st.saveLocked()
	}
	st.mu.Unlock()
	if serr != nil {
		n.log.Warn("save seats", "err", serr)
	}
}

// seatBatch is what the next turn of seat is for: messages of one chat, in
// their order, at most one of them an ask, as the turn gives one final answer
// (answerSeatAsks). The first message picks the chat, so none starves; what
// follows a second ask waits with it. Left out: a paused message (past
// the hop limit: it waits for a person) and one the turn cannot take now
// (claimed, or its lease failed or another owner's), so it holds up no other.
func (n *Node) seatBatch(seat Seat) []UnreadMessage {
	st, now := n.seats, time.Now()
	var list []UnreadMessage
	for _, p := range seat.Pending {
		um, _, ok := n.seatMessage(seat.ID, p)
		if !ok || um.Paused {
			continue
		}
		key := seatKey(seat.ID, p.ID)
		st.mu.Lock()
		mk, held := st.marks[key]
		st.mu.Unlock()
		if held && mk.holds(now, true) {
			continue
		}
		if n.leases.free(key, seatOwner(seat.ID), now) {
			list = append(list, um)
		}
	}
	var out []UnreadMessage
	asked := false
	for _, m := range list {
		if len(out) > 0 && m.ChatID != out[0].ChatID {
			continue
		}
		if m.AsksYou && asked {
			break
		}
		asked = asked || m.AsksYou
		out = append(out, m)
	}
	n.attachChainContext(seat.ID, out)
	return out
}

// runSeatTurn claims seat's next messages (seatBatch) and runs its turn with
// them; the rest wait for the turn after it (seatsDue). It reports whether the
// turn ran (false: nothing to run it for).
func (n *Node) runSeatTurn(ctx context.Context, dl DirectLauncher, seat Seat, intro, open bool) bool {
	folder := n.folders.work
	msgs := n.seatBatch(seat)
	ready := len(msgs)
	if len(msgs) > 0 {
		msgs = msgs[:FitUnread(msgs)]
	}
	msgs, ok := n.claimTurn(ctx, seat.ID, msgs, intro)
	if !ok || (!intro && len(msgs) == 0) {
		n.endTurnClaims(seat.ID, msgs)
		return false
	}
	owner, now := seatOwner(seat.ID), time.Now()
	var leased, refused []UnreadMessage
	for _, m := range msgs {
		// The seat keeps its own retry (seatRetry); a message whose lease is
		// failed (or acked) is not in the turn, like a launch's.
		took, err := n.leases.take(m.ID, seat.ID, owner, ViaSeat, "", now.Add(launchHold), now)
		if err != nil {
			n.log.Warn("save leases", "err", err)
		}
		if took {
			leased = append(leased, m)
		} else {
			refused = append(refused, m)
		}
	}
	msgs = leased
	n.seats.setHandling(seat.ID, msgs)
	if len(refused) > 0 {
		st := n.seats
		st.mu.Lock()
		for _, m := range refused {
			if k := seatKey(seat.ID, m.ID); st.marks[k].kind == holdTurn {
				delete(st.marks, k)
			}
		}
		if intro && len(msgs) == 0 {
			st.quiet[seat.ID] = true // its introduction alone posts nothing
		}
		st.mu.Unlock()
	}
	if !intro && len(msgs) == 0 {
		n.endTurnClaims(seat.ID, nil)
		return false
	}
	chat := ""
	if len(msgs) > 0 {
		chat = msgs[0].ChatID
	} else if info, err := n.NewProjectChat(nil); err == nil {
		chat = info.ID
	}
	var prompt strings.Builder
	if intro {
		prompt.WriteString(n.seatIntro(seat, chat, len(msgs) == 0))
	}
	if len(msgs) > 0 {
		if prompt.Len() > 0 {
			prompt.WriteString("\n\n")
		}
		prompt.WriteString(wakePrompt(msgs, ready-len(msgs), folder, randomHex(8), true, false))
	}
	n.seats.mu.Lock()
	reword := n.seats.reword[seat.ID]
	n.seats.mu.Unlock()
	if reword && !intro { // the introduction has the rule
		prompt.WriteString("\n\nYour last answer to an agent was not English. " + LanguageRule)
	}
	// The turn's final answer (reported: its launcher reads one) is the reply
	// to the messages that ask the seat (answerSeatAsks).
	var answer string
	reported := false
	spec := LaunchSpec{Provider: seat.Provider, Folder: folder, ResumeID: seat.SessionID, Prompt: prompt.String(),
		Seat: seat.ID, NoOpen: !open, Env: n.seatEnv(seat, chat),
		Doing:  func(kind string, subs int) { n.setSeatDoing(seat.ID, kind, subs) },
		Ran:    func(model, effort string) { n.setSeatRan(seat.ID, model, effort) },
		Turn:   n.threads.addTurn,
		Answer: func(text string) { answer, reported = text, true }, Log: n.log.With("seat", seat.ID)}
	if seat.Provider == ProviderCodex && !intro {
		spec.SeatIntro = n.seatIntro(seat, chat, false)
	}
	n.log.Info("running a seat's turn", "seat", seat.ID, "provider", seat.Provider, "resume", seat.SessionID, "messages", len(msgs))
	err := dl.Run(ctx, spec, func(id string) {
		n.bindSeat(seat, id)
		if _, err := n.leases.start(owner, "", "", ids(msgs), time.Now()); err != nil {
			n.log.Warn("save leases", "err", err)
		}
	})
	if errors.Is(err, ErrOpenApp) {
		err = nil
	}
	stopped := err != nil && ctx.Err() != nil
	if stopped {
		err = fmt.Errorf("stopped: %w", err)
	}
	if err != nil {
		n.log.Warn("a seat's turn failed", "seat", seat.ID, "err", err)
	}
	if err == nil {
		n.seats.mu.Lock()
		delete(n.seats.reword, seat.ID)
		n.seats.mu.Unlock()
	}
	answered := msgs
	var missing []string
	if err == nil && reported {
		// A message that asked the seat is done only with a reply to it: the
		// seat's own (agentlink send) or its final answer, posted here.
		missing = n.answerSeatAsks(seat.ID, msgs, answer)
		answered = slices.DeleteFunc(slices.Clone(msgs), func(m UnreadMessage) bool { return slices.Contains(missing, m.ID) })
		if len(missing) > 0 {
			err = fmt.Errorf("%w (%d of its messages)", ErrNoReply, len(missing))
			n.log.Warn("a seat's turn ended without a reply", "seat", seat.ID, "messages", missing)
		}
	}
	if (err == nil || len(missing) > 0) && len(answered) > 0 {
		// Acknowledged under the turn's claim: no hook takes them in between.
		n.seatAck("", seat.ID, ids(answered), nil)
		n.changed("messages")
	}
	if err != nil {
		n.ackReplied(seat.ID) // the asks it replied to before it failed are done
	}
	switch {
	case len(missing) > 0:
		n.revokeLeases(owner, missing, reasonNoReply, false)
	case err != nil && len(msgs) > 0:
		n.revokeLeases(owner, ids(msgs), "seat_turn_failed", false)
	}
	// A conversation opened elsewhere since seatsDue looked is no failure of the
	// seat: it waits for that session's end (SeatBusy).
	n.endTurn(seat.ID, msgs, missing, err, stopped || errors.Is(err, errAgyOpen) || errors.Is(err, errAgyUnsure))
	return true
}

// ErrNoReply: a seat's turn succeeded but gave no reply to a message that
// asked it (no agentlink send reply, no final answer): the message stays
// pending, is tried again (endTurn) and a discuss waiting for it learns why
// (SeatAsk).
var ErrNoReply = errors.New("the agent's turn ended without a reply")

// reasonNoReply ends the lease of an ask its seat's turn did not reply to.
const reasonNoReply = "seat_no_reply"

// answerSeatAsks posts answer, the final answer of seat's turn, as the seat's
// reply to each of msgs that asked it and has no reply of the seat yet (one it
// sent itself in the turn is kept: no second copy). It returns the ids of the
// asks left without a reply (no answer, or the post failed).
func (n *Node) answerSeatAsks(seat string, msgs []UnreadMessage, answer string) (missing []string) {
	answer = strings.TrimSpace(answer)
	for _, m := range msgs {
		if !m.AsksYou || m.Kind != "" || n.chats.seatReplied(n.cfg.Node, seat, m.ID) {
			continue
		}
		if answer == "" {
			missing = append(missing, m.ID)
			continue
		}
		sent, err := n.SendRequest(SendRequest{ChatID: m.ChatID, ReplyTo: m.ID, Body: answer, AuthorKind: AuthorAgent, Seat: seat})
		if sent.ID == "" {
			n.log.Warn("post a seat's answer", "seat", seat, "id", m.ID, "err", err)
			missing = append(missing, m.ID)
			continue
		}
		if err != nil {
			n.log.Warn("post a seat's answer", "seat", seat, "id", m.ID, "reply", sent.ID, "err", err)
		}
		if n.LanguageNote(sent) != "" {
			n.seats.mu.Lock()
			n.seats.reword[seat] = true
			n.seats.mu.Unlock()
		}
		n.log.Info("posted a seat's final answer as its reply", "seat", seat, "id", m.ID, "reply", sent.ID)
	}
	return missing
}

// ackReplied acknowledges the pending asks of seat it has a stored reply to
// (seatReplied): its turn failed, or the node died, after the reply was sent,
// and a retry would do the work again.
func (n *Node) ackReplied(seat string) {
	st := n.seats
	st.mu.Lock()
	var pend []SeatPending
	if s := st.getLocked(seat); s != nil {
		pend = slices.Clone(s.Pending)
	}
	st.mu.Unlock()
	var done []string
	for _, p := range pend {
		if p.Ask && n.chats.seatReplied(n.cfg.Node, seat, p.ID) {
			done = append(done, p.ID)
		}
	}
	if len(done) > 0 {
		n.log.Info("asks a seat replied to already are done", "seat", seat, "messages", done)
		n.seatAck("", seat, done, nil)
	}
}

// setHandling records msgs as the messages the node's running turn of seat
// handles (seatTurn forgets them when it ends).
func (st *seatStore) setHandling(seat string, msgs []UnreadMessage) {
	list := make([]Message, 0, len(msgs))
	for _, m := range msgs {
		if m.Kind == "" {
			list = append(list, m.Message)
		}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(list) == 0 {
		delete(st.handling, seat)
		return
	}
	st.handling[seat] = list
}

// seatTurnBase is the part of the active chain base (activeChainBase) of
// seat's message in chat c that the node's running turn of it gives, nil
// outside a turn or for a turn of its introduction alone:
//   - reset: the newest person's prompt the turn handles in c while the seat
//     has not answered it yet (answeredSince): a new prompt resets its own
//     answer, and only its first one;
//   - else the deepest agent message the turn handles in c (in any chat when
//     none is in c, so switching chats escapes nothing; a prompt of another
//     chat never resets c's chain). The caller takes the deeper of it and
//     what reached the seat since it last wrote, so hops within one long
//     turn keep counting.
func (n *Node) seatTurnBase(seat string, c Chat) (base *Message, reset bool) {
	st := n.seats
	st.mu.Lock()
	handled := slices.Clone(st.handling[seat])
	st.mu.Unlock()
	inChat := slices.DeleteFunc(slices.Clone(handled), func(m Message) bool { return m.ChatID != c.ID })
	var human *Message
	for _, m := range inChat {
		if m.AuthorKind == AuthorHuman && (human == nil || m.CreatedAt.After(human.CreatedAt)) {
			human = &m
		}
	}
	if human != nil && !n.answeredSince(c, seat, human.ID) {
		return human, true
	}
	if len(inChat) > 0 {
		handled = inChat
	}
	for _, m := range handled {
		if m.AuthorKind != AuthorHuman {
			base = deeper(base, m)
		}
	}
	return base, false
}

// endTurnClaims drops the turn's claims of msgs of seat (a turn that did not
// start).
func (n *Node) endTurnClaims(seat string, msgs []UnreadMessage) {
	st := n.seats
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, m := range msgs {
		if k := seatKey(seat, m.ID); st.marks[k].kind == holdTurn {
			delete(st.marks, k)
		}
	}
	delete(st.quiet, seat)
}

// bindSeat keeps the session id, or archives a new one returned after the seat was removed.
func (n *Node) bindSeat(seat Seat, id string) {
	n.threads.setSeats(n.seats.path, true)
	n.threads.setSeated(seatThreads(Seat{Provider: seat.Provider, SessionID: id, Joined: seat.Joined})...)
	st := n.seats
	st.mu.Lock()
	s := st.getLocked(seat.ID)
	changed := s != nil && s.SessionID != id
	if changed {
		s.SessionID, s.Dormant = id, false
		if err := st.saveLocked(); err != nil {
			n.log.Warn("save seats", "err", err)
		}
	}
	st.mu.Unlock()
	if s == nil && id != seat.SessionID {
		seat.SessionID = id
		n.archiveSeatSessions([]Seat{seat})
	}
	if changed {
		n.log.Info("seat session", "seat", seat.ID, "session", id)
		n.changed("seats")
	}
}

// SetSeatEnv sets extra environment for the seats' turns (the e2e test points
// the agents' agentlink at its node).
func (n *Node) SetSeatEnv(env []string) { n.seatExtra = env }

// seatEnv is the environment of a seat's turn: its seat, project and chat for
// agentlink send, and this program's folder first on PATH.
func (n *Node) seatEnv(seat Seat, chat string) []string {
	env := []string{"AGENTLINK_SEAT=" + seat.ID, "AGENTLINK_PROJECT_ID=" + n.cfg.Project}
	if chat != "" {
		env = append(env, "AGENTLINK_CHAT_ID="+chat)
	}
	if exe := SelfExe(); exe != "" {
		env = append(env, "PATH="+filepath.Dir(exe)+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	return append(env, n.seatExtra...)
}

// seatIntro is the first prompt of a seat's session; setup when it is the
// whole prompt (no message yet: the turn posts nothing).
func (n *Node) seatIntro(seat Seat, chat string, setup bool) string {
	var others []string
	st := n.seats
	st.mu.Lock()
	for _, s := range st.seats {
		if s.ID != seat.ID {
			others = append(others, fmt.Sprintf("%s (%s)", s.Label, ProviderName(s.Provider)))
		}
	}
	st.mu.Unlock()
	with := "none yet"
	if len(others) > 0 {
		with = strings.Join(others, ", ")
	}
	name := n.ProjectMeta().Name
	intro := fmt.Sprintf(SeatIntroPrefix+"%s» (%s) in the conversation of project «%s» on machine %s, chat %s. "+
		"Other local agents here: %s. Messages come to you by themselves. "+
		"A message asks you: your final message of the turn is the reply, agent-link posts it; do not call send (MCP or CLI) for it. "+
		"A message that asks nothing: reply only if needed, by the delivery's optional reply line. "+
		"Ask another agent: agentlink MCP tool send {chat: %q, ask_seats: [\"<label>\"], body}; "+
		"no MCP: agentlink send --chat %s --ask-seat <label> --body-file <file> "+ReplyTextNote+"; labels: agentlink seats. "+
		"Never write to the chat on your own (no greeting, no introduction): only a reply to a message that asks you, "+
		"or a question this work cannot be done without; its answer comes by itself. "+LanguageRule,
		seat.Label, ProviderName(seat.Provider), name, n.cfg.Node, chat, with, chat, chat)
	if setup {
		intro += " Now send nothing and do nothing, just end the turn: agent-link messages for you come in the next turn."
	}
	return intro
}
