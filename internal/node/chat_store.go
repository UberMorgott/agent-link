package node

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// chatStore persists chats as JSON files under the data directory:
//
//	chats/<chat id>/chat.json            Chat
//	chats/<chat id>/messages/<id>.json   chatRecord: a message with its local sequence number
//	chats/<chat id>/held.json            held statuses (JobHeld): author/request id -> status
//	chat_views.json                      ChatView per chat id, this node only
//
// Status updates are not kept: only the latest one per job, in memory, except
// held ones, which never repeat.
type chatStore struct {
	dir string
	bad []string // corrupt files moved aside at open (readRecord)

	mu    sync.Mutex
	chats map[string]*chatState
	byMsg map[string]string // message id -> chat id
	views map[string]ChatView
	// gens is the open generation of each conversation key of keyed chats:
	// the highest generation seen, plus one when that one is closed. It is
	// rebuilt from the chats on open.
	gens map[string]uint32
	// replies: message id -> participants that replied to it (reply_to), from
	// any chat, with the time of their first reply.
	replies map[string]map[string]time.Time
}

type chatState struct {
	chat  Chat
	msgs  []chatRecord   // by Seq
	index map[string]int // message id -> position in msgs
	// jobs is the latest status update per job, keyed by author and request
	// id; a job's final reply removes it (done).
	jobs map[string]Message
	done map[string]bool
	// heard is when this node last heard of each job (its clock, not the
	// author's), for how fresh a running job's activity is (ActivityExpire).
	heard map[string]time.Time
}

// chatRecord is one chat message as stored on this node. Seq numbers the
// messages of a chat in the order this node stored them.
type chatRecord struct {
	Seq        uint64    `json:"seq"`
	Message    Message   `json:"message"`
	ReceivedAt time.Time `json:"received_at"`
	// Unread: this node's sessions have not acknowledged the message yet (set
	// for new messages of other nodes, and for this node's own messages a
	// person wrote); ReadAt is when one did. Records stored before unread
	// tracking have neither and count as read.
	Unread bool      `json:"unread,omitempty"`
	ReadAt time.Time `json:"read_at,omitzero"`
	// Assigned is who on this node answers a request that asks it: "worker" or
	// "session:<id>", set once (ClaimRun, Ack).
	Assigned string `json:"assigned,omitempty"`
	// Session is the live session of this node that wrote this node's own
	// message (agentlink send inside it): replies to the message go to it.
	// Local only, never sent.
	Session string `json:"session,omitempty"`
	// Agent and AgentType: the subagent of Session that wrote it (Claude
	// Code's agent_id, agent_type), whose hooks take the replies while it
	// lives (UnreadMessage.ForAgent). Local only, never sent.
	Agent     string `json:"agent,omitempty"`
	AgentType string `json:"agent_type,omitempty"`
	// Orphaned is the session this unread message waited for when it ended or
	// expired (OrphanReplies): it needs a person, who reads it or hands it to
	// a live session (Reassign). Local only, never sent.
	Orphaned   string    `json:"orphaned,omitempty"`
	OrphanedAt time.Time `json:"orphaned_at,omitzero"`
	// Reopened is the session whose end handed this request back, unread again
	// (reopenStranded). It stays for good, also once that session is back and
	// its Orphaned mark dropped: a request is handed back once. Local only,
	// never sent.
	Reopened string `json:"reopened,omitempty"`
	// ReassignedTo is the session a person or agent handed this unread
	// message to (Reassign): it waits for that session alone, live or not,
	// like a reply for its asker (routeOf). Local only, never sent.
	ReassignedTo string `json:"reassigned_to,omitempty"`
	// AbandonedAt: on this node's own question, when its asker's direct
	// discuss wait timed out with no reply (AbandonAsk). A seat's reply to it
	// from then on stays in history only: unread for no session (no hook,
	// wake or orphan hand-over) and pushed to no seat. Local only, never sent.
	AbandonedAt time.Time `json:"abandoned_at,omitzero"`
	// Receipts: on this node's own messages, the latest receipt per recipient.
	Receipts map[string]Receipt `json:"receipts,omitempty"`
	// SeatRead: on this node's own messages, the asked seats that acknowledged
	// it, with the label each had then (seatDelivery).
	SeatRead map[string]string `json:"seat_read,omitempty"`
	// SeatLeft: likewise, the asked seats that left before they took it.
	SeatLeft map[string]string `json:"seat_left,omitempty"`
	// Attempts: on this node's own messages, the latest delivery attempt
	// events per recipient (at most maxAttemptsKept each), oldest first.
	Attempts map[string][]Attempt `json:"attempts,omitempty"`
}

var errChatMismatch = errors.New("chat participants or area differ from the stored chat")

func openChatStore(dir string) (*chatStore, error) {
	root := filepath.Join(dir, "chats")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	cs := &chatStore{dir: dir, chats: map[string]*chatState{}, byMsg: map[string]string{}, views: map[string]ChatView{},
		gens: map[string]uint32{}, replies: map[string]map[string]time.Time{}}
	if _, err := readRecord(filepath.Join(dir, "chat_views.json"), &cs.views, &cs.bad); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if !e.IsDir() || !validID(e.Name()) {
			continue
		}
		st := newChatState()
		ok, err := readRecord(filepath.Join(root, e.Name(), "chat.json"), &st.chat, &cs.bad)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			return nil, err
		case !ok:
			continue // its messages stay on disk, without their chat
		}
		if _, err := readRecord(filepath.Join(root, e.Name(), "held.json"), &st.jobs, &cs.bad); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		files, err := jsonFiles(filepath.Join(root, e.Name(), "messages"))
		if err != nil {
			return nil, err
		}
		for _, f := range files {
			var r chatRecord
			if ok, err := readRecord(f, &r, &cs.bad); err != nil {
				return nil, err
			} else if ok {
				st.msgs = append(st.msgs, r)
			}
		}
		slices.SortFunc(st.msgs, func(a, b chatRecord) int { return compareSeq(a.Seq, b.Seq) })
		for i, r := range st.msgs {
			st.index[r.Message.ID] = i
			cs.byMsg[r.Message.ID] = st.chat.ID
			st.noteDone(r.Message)
			st.clearHeld(r.Message)
			cs.noteReplyLocked(r.Message)
		}
		cs.chats[st.chat.ID] = st
		cs.noteGenLocked(st.chat)
	}
	return cs, nil
}

// noteGenLocked advances the open generation of c's key: to c's generation,
// or past it when c is closed. The caller holds cs.mu.
func (cs *chatStore) noteGenLocked(c Chat) {
	if !c.Keyed() {
		return
	}
	g := c.Gen
	if c.Closed() {
		g++
	}
	k := c.key()
	cs.gens[k] = max(cs.gens[k], g)
}

// gen returns the open generation of a conversation key.
func (cs *chatStore) gen(key string) uint32 {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.gens[key]
}

// noteReplyLocked indexes m as a reply of its author. The caller holds cs.mu.
func (cs *chatStore) noteReplyLocked(m Message) {
	if m.Kind != "" || m.ReplyTo == "" {
		return
	}
	by := cs.replies[m.ReplyTo]
	if by == nil {
		by = map[string]time.Time{}
		cs.replies[m.ReplyTo] = by
	}
	if at, ok := by[m.From]; !ok || m.CreatedAt.Before(at) {
		by[m.From] = m.CreatedAt
	}
}

// repliedBy returns who replied to message id, with when.
func (cs *chatStore) repliedBy(id string) map[string]time.Time {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return maps.Clone(cs.replies[id])
}

// seatReplied reports whether seat of node self replied to message id, in any
// chat: a reply to a chat cleared since goes to the open one (openChatOf). The
// chats are searched only when the reply index has a reply of self.
func (cs *chatStore) seatReplied(self, seat, id string) bool {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if _, ok := cs.replies[id][self]; !ok {
		return false
	}
	for _, st := range cs.chats {
		for i := range st.msgs {
			if m := &st.msgs[i].Message; m.ReplyTo == id && m.From == self && isSeatReply(*m, id) && m.Agent.Seat == seat {
				return true
			}
		}
	}
	return false
}

func newChatState() *chatState {
	return &chatState{index: map[string]int{}, jobs: map[string]Message{}, done: map[string]bool{}, heard: map[string]time.Time{}}
}

func compareSeq(a, b uint64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func (cs *chatStore) chatDir(id string) string { return filepath.Join(cs.dir, "chats", id) }

// ensure stores c unless its chat is known. A known chat must have the same
// participants and area (and in a project the same pinned ids and mode). It reports whether c is new.
func (cs *chatStore) ensure(c Chat) (bool, error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if st := cs.chats[c.ID]; st != nil {
		// An older peer sends no generation (0): the id already names it. A
		// standalone project chat's members change (setMembers), so a peer may
		// send another revision's list.
		same := slices.Equal(st.chat.Participants, c.Participants) && slices.Equal(st.chat.ParticipantIDs, c.ParticipantIDs)
		if (!same && c.Mode != ChatModeProject) || st.chat.Area != c.Area || (c.Gen != 0 && st.chat.Gen != c.Gen) ||
			st.chat.Project != c.Project || st.chat.Mode != c.Mode {
			return false, errChatMismatch
		}
		return false, nil
	}
	if c.Gen != 0 && !c.Keyed() {
		return false, errChatMismatch // a generation belongs to a keyed chat only (never a standalone one)
	}
	c.CloseID, c.ClosedBy, c.ClosedAt, c.Joined = "", "", time.Time{}, nil
	if err := os.MkdirAll(filepath.Join(cs.chatDir(c.ID), "messages"), 0o700); err != nil {
		return false, err
	}
	if err := writeJSON(filepath.Join(cs.chatDir(c.ID), "chat.json"), c); err != nil {
		return false, err
	}
	st := newChatState()
	st.chat = c
	cs.chats[c.ID] = st
	cs.noteGenLocked(c)
	return true, nil
}

// setMembers stores c's participants, pinned ids, owner and revision on its
// known chat. A participant it adds joins after the chat's last message
// (Chat.Joined). It returns the stored chat.
func (cs *chatStore) setMembers(c Chat) (Chat, error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	st := cs.chats[c.ID]
	if st == nil {
		return Chat{}, fmt.Errorf("%w %s", ErrUnknownChat, c.ID)
	}
	next := st.chat
	next.Participants, next.ParticipantIDs, next.Owner, next.Rev = c.Participants, c.ParticipantIDs, c.Owner, c.Rev
	next.Joined = map[string]uint64{}
	var last uint64
	if len(st.msgs) > 0 {
		last = st.msgs[len(st.msgs)-1].Seq
	}
	for _, p := range next.Participants {
		switch {
		case !slices.Contains(st.chat.Participants, p):
			next.Joined[p] = last
		case st.chat.Joined[p] > 0:
			next.Joined[p] = st.chat.Joined[p]
		}
	}
	if len(next.Joined) == 0 {
		next.Joined = nil
	}
	if err := writeJSON(filepath.Join(cs.chatDir(c.ID), "chat.json"), next); err != nil {
		return Chat{}, err
	}
	st.chat = next
	return next, nil
}

// setPrev records on known chat id the chat it took over from (Chat.Prev).
func (cs *chatStore) setPrev(id, prev string) error {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	st := cs.chats[id]
	if st == nil {
		return fmt.Errorf("%w %s", ErrUnknownChat, id)
	}
	if st.chat.Prev == prev || prev == id {
		return nil
	}
	next := st.chat
	next.Prev = prev
	if err := writeJSON(filepath.Join(cs.chatDir(id), "chat.json"), next); err != nil {
		return err
	}
	st.chat = next
	return nil
}

func (cs *chatStore) get(id string) (Chat, bool) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	st := cs.chats[id]
	if st == nil {
		return Chat{}, false
	}
	return st.chat, true
}

// put stores m, a message or a control message of a known chat, unless its id
// is stored already; a new message is unread for this node's sessions when
// unread. A close message closes the chat; of concurrent closes the smallest
// message id wins everywhere. It returns the stored record (the earlier one for
// a duplicate), whether m is new and whether it closed the chat.
func (cs *chatStore) put(m Message, unread bool) (chatRecord, bool, bool, error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	st := cs.chats[m.ChatID]
	if st == nil {
		return chatRecord{}, false, false, fmt.Errorf("%w %s", ErrUnknownChat, m.ChatID)
	}
	if i, ok := st.index[m.ID]; ok {
		return st.msgs[i], false, false, nil
	}
	var seq uint64 = 1
	if len(st.msgs) > 0 {
		seq = st.msgs[len(st.msgs)-1].Seq + 1
	}
	if unread && cs.abandonedReplyLocked(m) {
		unread = false // its asker stopped waiting (abandon): history only
	}
	r := chatRecord{Seq: seq, Message: m, ReceivedAt: time.Now().UTC(), Unread: unread && m.Kind == ""}
	if err := writeJSON(filepath.Join(cs.chatDir(m.ChatID), "messages", m.ID+".json"), r); err != nil {
		return chatRecord{}, false, false, err
	}
	st.index[m.ID] = len(st.msgs)
	st.msgs = append(st.msgs, r)
	cs.byMsg[m.ID] = m.ChatID
	st.noteDone(m)
	cs.noteReplyLocked(m)
	if st.clearHeld(m) {
		cs.saveHeldLocked(st)
	}
	closed := false
	if m.Kind == KindChatClose && (st.chat.CloseID == "" || m.ID < st.chat.CloseID) {
		c := st.chat
		closed = c.CloseID == ""
		c.CloseID, c.ClosedBy, c.ClosedAt = m.ID, m.From, m.CreatedAt
		if err := writeJSON(filepath.Join(cs.chatDir(m.ChatID), "chat.json"), c); err != nil {
			return r, true, false, err
		}
		st.chat = c
		cs.noteGenLocked(c)
	}
	return r, true, closed, nil
}

// updateLocked rewrites the record of message id after fn changed it; fn
// reports whether it did. The caller holds cs.mu.
func (cs *chatStore) updateLocked(id string, fn func(r *chatRecord) bool) (chatRecord, bool, error) {
	st := cs.chats[cs.byMsg[id]]
	if st == nil {
		return chatRecord{}, false, nil
	}
	i := st.index[id]
	r := st.msgs[i]
	r.Receipts = maps.Clone(r.Receipts)
	r.Attempts = maps.Clone(r.Attempts)
	if !fn(&r) {
		return st.msgs[i], false, nil
	}
	if err := writeJSON(filepath.Join(cs.chatDir(st.chat.ID), "messages", id+".json"), r); err != nil {
		return st.msgs[i], false, err
	}
	st.msgs[i] = r
	return r, true, nil
}

// markRead acknowledges message id for this node: it is read from now on, and
// a request that asks this node and has no one assigned yet goes to owner.
// It returns the record and whether it was unread.
func (cs *chatStore) markRead(id, owner, self string) (chatRecord, bool, error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	wasUnread := false
	r, _, err := cs.updateLocked(id, func(r *chatRecord) bool {
		changed := false
		if r.Unread && r.ReadAt.IsZero() {
			r.ReadAt, wasUnread, changed = time.Now().UTC(), true, true
		}
		if owner != "" && r.Assigned == "" && r.Message.Asks(self) {
			r.Assigned, changed = owner, true
		}
		return changed
	})
	return r, wasUnread, err
}

// setSession records the live session that wrote this node's message id, and
// its subagent (agent, of type typ; "" for the main agent).
func (cs *chatStore) setSession(id, session, agent, typ string) error {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	_, _, err := cs.updateLocked(id, func(r *chatRecord) bool {
		if r.Session == session && r.Agent == agent && r.AgentType == typ {
			return false
		}
		r.Session, r.Agent, r.AgentType = session, agent, typ
		return true
	})
	return err
}

// isSeatReply reports whether m is a seat's reply to message ask.
func isSeatReply(m Message, ask string) bool {
	return m.Kind == "" && m.ReplyTo == ask && m.Agent != nil && m.Agent.Seat != ""
}

// abandonedReplyLocked reports whether m is a seat's reply to a question
// whose asker stopped waiting (chatRecord.AbandonedAt). The caller holds cs.mu.
func (cs *chatStore) abandonedReplyLocked(m Message) bool {
	if m.ReplyTo == "" || !isSeatReply(m, m.ReplyTo) {
		return false
	}
	st := cs.chats[cs.byMsg[m.ReplyTo]]
	if st == nil {
		return false
	}
	i, ok := st.index[m.ReplyTo]
	return ok && !st.msgs[i].AbandonedAt.IsZero()
}

// abandoned reports whether question id was abandoned (chatRecord.AbandonedAt).
func (cs *chatStore) abandoned(id string) bool {
	if id == "" {
		return false
	}
	r, ok := cs.message(id)
	return ok && !r.AbandonedAt.IsZero()
}

// abandon marks question id of chat abandoned unless seat already replied to
// it; answered reports that reply. Under cs.mu, like put, so a reply is
// either stored before (answered) or stored unread for no one (put).
func (cs *chatStore) abandon(chat, id, seat string) (answered bool, err error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	st := cs.chats[chat]
	if st == nil || cs.byMsg[id] != chat {
		return false, fmt.Errorf("%w %s in chat %s", ErrUnknownMessage, id, chat)
	}
	for _, r := range slices.Backward(st.msgs) {
		if r.Message.ID == id {
			break
		}
		if isSeatReply(r.Message, id) && r.Message.Agent.Seat == seat {
			return true, nil
		}
	}
	now := time.Now().UTC()
	_, _, err = cs.updateLocked(id, func(r *chatRecord) bool {
		if !r.AbandonedAt.IsZero() {
			return false
		}
		r.AbandonedAt = now
		return true
	})
	return false, err
}

// resume drops question id's abandon mark: its asker waits again.
func (cs *chatStore) resume(id string) error {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	_, _, err := cs.updateLocked(id, func(r *chatRecord) bool {
		if r.AbandonedAt.IsZero() {
			return false
		}
		r.AbandonedAt = time.Time{}
		return true
	})
	return err
}

// markOrphaned marks the unread messages ids as waiting for session sid,
// which is gone (chatRecord.Orphaned). It returns the ones newly marked.
func (cs *chatStore) markOrphaned(ids []string, sid string) ([]string, error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	now := time.Now().UTC()
	var out []string
	for _, id := range ids {
		_, changed, err := cs.updateLocked(id, func(r *chatRecord) bool {
			if !r.Unread || !r.ReadAt.IsZero() || r.Orphaned == sid {
				return false
			}
			r.Orphaned, r.OrphanedAt = sid, now
			return true
		})
		if err != nil {
			return out, err
		}
		if changed {
			out = append(out, id)
		}
	}
	return out, nil
}

// strandedLocked reports whether r is a request to self that a session read
// and took (Ack: Assigned "session:<id>") since since and nobody of self
// answered, not handed back before (Reopened). Answered is a reply to it
// (reply_to) or any message self wrote in its chat st once it was read: its
// session answering without reply_to or under a later ask, another session or
// the person taking it up. The caller holds cs.mu.
func (cs *chatStore) strandedLocked(st *chatState, r chatRecord, self string, since time.Time) bool {
	if !r.Unread || r.ReadAt.Before(since) || r.Reopened != "" || r.Orphaned != "" || r.Message.Kind != "" || r.Message.From == self ||
		assignedSession(r) == "" || !r.Message.Asks(self) {
		return false
	}
	if _, answered := cs.replies[r.Message.ID][self]; answered {
		return false
	}
	for i := len(st.msgs) - 1; i >= 0 && st.msgs[i].Seq > r.Seq; i-- {
		if o := st.msgs[i]; o.Message.From == self && o.Message.Kind == "" && !o.ReceivedAt.Before(r.ReadAt) {
			return false
		}
	}
	return true
}

// stranded lists the sessions that hold a stranded request (strandedLocked)
// read before until, each with when it read the first of them.
func (cs *chatStore) stranded(self string, since, until time.Time) map[string]time.Time {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	out := map[string]time.Time{}
	for _, st := range cs.chats {
		for _, r := range st.msgs {
			if !cs.strandedLocked(st, r, self, since) || !r.ReadAt.Before(until) {
				continue
			}
			if at, ok := out[assignedSession(r)]; !ok || r.ReadAt.Before(at) {
				out[assignedSession(r)] = r.ReadAt
			}
		}
	}
	return out
}

// reopenStranded hands back the stranded requests of session sid
// (strandedLocked) that gone, given when sid read one, reports it gone for:
// unread again and nobody's, so a live session, a wake or a launch takes
// them, marked Orphaned (shown as needing a person until one does) and
// Reopened (a request is handed back once, whoever takes it then). It returns
// their ids.
func (cs *chatStore) reopenStranded(sid, self string, since time.Time, gone func(readAt time.Time) bool) ([]string, error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	now := time.Now().UTC()
	var ids []string
	for _, st := range cs.chats {
		for _, r := range st.msgs {
			if assignedSession(r) == sid && cs.strandedLocked(st, r, self, since) && gone(r.ReadAt) {
				ids = append(ids, r.Message.ID)
			}
		}
	}
	var out []string
	for _, id := range ids {
		_, changed, err := cs.updateLocked(id, func(r *chatRecord) bool {
			r.ReadAt, r.Assigned, r.Orphaned, r.OrphanedAt, r.Reopened = time.Time{}, "", sid, now, sid
			return true
		})
		if err != nil {
			return out, err
		}
		if changed {
			out = append(out, id)
		}
	}
	return out, nil
}

// clearOrphaned drops the Orphaned mark of session sid (it is live again):
// its replies are its own again (Reopened stays: a request handed back is not
// handed back again). It returns the ids cleared.
func (cs *chatStore) clearOrphaned(sid string) ([]string, error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	var ids []string
	for _, st := range cs.chats {
		for _, r := range st.msgs {
			if r.Orphaned == sid {
				ids = append(ids, r.Message.ID)
			}
		}
	}
	for _, id := range ids {
		if _, _, err := cs.updateLocked(id, func(r *chatRecord) bool {
			r.Orphaned, r.OrphanedAt = "", time.Time{}
			return true
		}); err != nil {
			return ids, err
		}
	}
	return ids, nil
}

// reassign hands unread message id to session sid in place of whoever it was
// for (ReassignedTo, Assigned "session:<sid>") and drops its Orphaned mark.
// Without force only an orphaned message moves (ErrNotOrphaned). It fails for
// a message that is not unread (ErrBadRequest) or not known (ErrUnknownMessage).
func (cs *chatStore) reassign(id, sid string, force bool) (chatRecord, error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.chats[cs.byMsg[id]] == nil {
		return chatRecord{}, fmt.Errorf("%w %s", ErrUnknownMessage, id)
	}
	var bad error
	r, _, err := cs.updateLocked(id, func(r *chatRecord) bool {
		switch {
		case r.Message.Kind != "" || !r.Unread || !r.ReadAt.IsZero():
			bad = fmt.Errorf("%w: message %s is not unread", ErrBadRequest, id)
			return false
		case r.Orphaned == "" && !force:
			bad = fmt.Errorf("%w: %s", ErrNotOrphaned, id)
			return false
		}
		r.Assigned, r.ReassignedTo, r.Orphaned, r.OrphanedAt = "session:"+sid, sid, "", time.Time{}
		return true
	})
	if bad != nil {
		return chatRecord{}, bad
	}
	return r, err
}

// unassign takes message id from owner (a seat that is gone): nobody is
// assigned and an unread message is unread again, for normal routing. It
// reports whether it changed.
func (cs *chatStore) unassign(id, owner string) (bool, error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	_, changed, err := cs.updateLocked(id, func(r *chatRecord) bool {
		if r.Assigned != owner {
			return false
		}
		r.Assigned = ""
		if r.Unread {
			r.ReadAt = time.Time{}
		}
		return true
	})
	return changed, err
}

// claim assigns request id to owner unless someone is assigned already or a
// session read it before (a read request is the session's to answer). It
// reports whether owner holds it now, and whether it was unread.
func (cs *chatStore) claim(id, owner string) (ok, wasUnread bool, err error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	r, _, err := cs.updateLocked(id, func(r *chatRecord) bool {
		if r.Assigned != "" || (r.Unread && !r.ReadAt.IsZero()) {
			return false
		}
		r.Assigned, wasUnread = owner, r.Unread && r.ReadAt.IsZero()
		if wasUnread {
			r.ReadAt = time.Now().UTC()
		}
		return true
	})
	return err == nil && r.Assigned == owner, wasUnread, err
}

// applyReceipt records peer's receipt on this node's message id, unless an
// equal or later state is known. It reports whether anything changed.
func (cs *chatStore) applyReceipt(peer string, rc Receipt) (bool, error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	_, changed, err := cs.updateLocked(rc.ID, func(r *chatRecord) bool {
		if r.Message.Kind != "" || !slices.Contains(cs.chats[r.Message.ChatID].chat.Participants, peer) {
			return false
		}
		if old, ok := r.Receipts[peer]; ok && stateRank(old.State) >= stateRank(rc.State) {
			return false
		}
		if r.Receipts == nil {
			r.Receipts = map[string]Receipt{}
		}
		r.Receipts[peer] = rc
		return true
	})
	return changed, err
}

// seatRead records that seat (label), asked by this node's message id,
// acknowledged it. It reports whether anything changed.
func (cs *chatStore) seatRead(id, seat, label string) (bool, error) {
	return cs.noteSeat(id, seat, label, func(r *chatRecord) *map[string]string { return &r.SeatRead })
}

// seatLeft records that seat (label), asked by this node's message id, left
// before it acknowledged it. It reports whether anything changed.
func (cs *chatStore) seatLeft(id, seat, label string) (bool, error) {
	return cs.noteSeat(id, seat, label, func(r *chatRecord) *map[string]string { return &r.SeatLeft })
}

func (cs *chatStore) noteSeat(id, seat, label string, of func(r *chatRecord) *map[string]string) (bool, error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	_, changed, err := cs.updateLocked(id, func(r *chatRecord) bool {
		m := of(r)
		if _, ok := (*m)[seat]; ok || !slices.Contains(r.Message.AskSeats, seat) {
			return false
		}
		next := map[string]string{seat: label}
		maps.Copy(next, *m)
		*m = next
		return true
	})
	return changed, err
}

// applyAttempt records peer's delivery attempt event on this node's message
// a.ID, keeping the latest maxAttemptsKept per peer. A repeat (same event and
// time) changes nothing. It reports whether anything changed.
func (cs *chatStore) applyAttempt(peer string, a Attempt) (bool, error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	_, changed, err := cs.updateLocked(a.ID, func(r *chatRecord) bool {
		if r.Message.Kind != "" || !slices.Contains(cs.chats[r.Message.ChatID].chat.Participants, peer) {
			return false
		}
		list := r.Attempts[peer]
		if slices.ContainsFunc(list, func(o Attempt) bool { return o.Event == a.Event && o.At.Equal(a.At) }) {
			return false
		}
		list = append(slices.Clone(list), a)
		slices.SortStableFunc(list, func(x, y Attempt) int { return x.At.Compare(y.At) })
		if len(list) > maxAttemptsKept {
			list = list[len(list)-maxAttemptsKept:]
		}
		if r.Attempts == nil {
			r.Attempts = map[string][]Attempt{}
		}
		r.Attempts[peer] = list
		return true
	})
	return changed, err
}

// unread returns the records this node's sessions have not acknowledged, with
// their chats, oldest first.
func (cs *chatStore) unread() []unreadRecord {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	var out []unreadRecord
	for _, st := range cs.chats {
		for _, r := range st.msgs {
			if r.Unread && r.ReadAt.IsZero() {
				out = append(out, unreadRecord{chat: st.chat, rec: r})
			}
		}
	}
	return out
}

type unreadRecord struct {
	chat Chat
	rec  chatRecord
}

// noteDone records a final reply: the job it ends shows no activity anymore.
// A worker's reply carries its final JobStatus; a live session's agent answers
// with a plain reply (author_kind agent), which ends that node's activity on
// the request too: a session that keeps working afterwards (or an older peer
// that never sends its idle status) must not show "reading" it forever. A held
// job is left to clearHeld.
func (st *chatState) noteDone(m Message) {
	if m.Kind != "" || m.ReplyTo == "" {
		return
	}
	final := m.JobStatus == JobCompleted || m.JobStatus == JobFailed
	if !final && (m.JobStatus != "" || m.AuthorKind != AuthorAgent) {
		return
	}
	key := m.From + "/" + m.ReplyTo
	if j, ok := st.jobs[key]; ok && j.JobStatus == JobHeld && !final {
		return
	}
	st.done[key] = true
	st.dropJobs(key)
}

// jobKey keys a job's status: its author and request, and for a live
// session's status the session (several sessions of one node may work on one
// request, each with its own line).
func jobKey(m Message) string {
	k := m.From + "/" + m.ReplyTo
	if m.ActivityInfo != nil && m.ActivityInfo.Session != "" {
		k += "/" + m.ActivityInfo.Session
		if m.ActivityInfo.AgentID != "" {
			k += "/" + m.ActivityInfo.AgentID
		}
	}
	return k
}

// dropJobs removes the job of base (author/request) and every session's job
// of it.
func (st *chatState) dropJobs(base string) {
	for key := range st.jobs {
		if key == base || strings.HasPrefix(key, base+"/") {
			delete(st.jobs, key)
			delete(st.heard, key)
		}
	}
	delete(st.heard, base)
}

// noteStatus keeps m as the latest status of its job unless the job already
// ended or m is older than the kept one. It reports whether m was kept.
func (cs *chatStore) noteStatus(m Message) bool {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	st := cs.chats[m.ChatID]
	if st == nil {
		return false
	}
	base, key := m.From+"/"+m.ReplyTo, jobKey(m)
	if st.done[base] || st.done[key] {
		return false
	}
	old, had := st.jobs[key]
	wasHeld := had && old.JobStatus == JobHeld
	if m.JobStatus == JobCompleted || m.JobStatus == JobFailed {
		// A job that ends without a reply of its own (answered another way);
		// a session's end ends only that session's line.
		st.done[key] = true
		if key == base {
			st.dropJobs(base)
		} else {
			delete(st.jobs, key)
			delete(st.heard, key)
		}
		if wasHeld {
			cs.saveHeldLocked(st)
		}
		return true
	}
	if had && m.JobStatus != JobHeld && !wasHeld {
		oldSeq, newSeq := activitySeq(old), activitySeq(m)
		if newSeq < oldSeq || (newSeq == oldSeq && m.CreatedAt.Before(old.CreatedAt)) {
			return false
		}
	}
	if had && (wasHeld || m.JobStatus == JobHeld) && m.CreatedAt.Before(old.CreatedAt) {
		return false
	}
	if m.JobStatus == JobRunning && mainSession(m) && !st.replaceSessionLine(key, m) {
		return false
	}
	st.jobs[key] = m
	st.heard[key] = time.Now().UTC()
	if wasHeld || m.JobStatus == JobHeld {
		cs.saveHeldLocked(st)
	}
	return true
}

// clearHeld drops the held requests of m's author that m answers: the one it
// replies to, or all of them when a person wrote m (no JobStatus). Only a
// message written after the held status counts; both come from one node.
func (st *chatState) clearHeld(m Message) bool {
	if m.Kind != "" {
		return false
	}
	changed := false
	for key, j := range st.jobs {
		if j.JobStatus == JobHeld && j.From == m.From && (j.ReplyTo == m.ReplyTo || m.JobStatus == "") &&
			!m.CreatedAt.Before(j.CreatedAt) {
			delete(st.jobs, key)
			delete(st.heard, key)
			changed = true
		}
	}
	return changed
}

// saveHeldLocked persists st's held statuses: unlike queued and running ones
// they are never refreshed, so a restart must not lose them. A failed write
// only loses them on the next restart. The caller holds cs.mu.
func (cs *chatStore) saveHeldLocked(st *chatState) {
	held := map[string]Message{}
	for key, m := range st.jobs {
		if m.JobStatus == JobHeld {
			held[key] = m
		}
	}
	_ = writeJSON(filepath.Join(cs.chatDir(st.chat.ID), "held.json"), held)
}

// mainSession reports whether m is a live session's own status (not a
// subagent's, not the worker's).
func mainSession(m Message) bool {
	return m.ActivityInfo != nil && m.ActivityInfo.Session != "" && m.ActivityInfo.AgentID == ""
}

// replaceSessionLine keeps one running line per live session's main agent: a
// session that moved on to another request (its hook took a new batch without
// ending the old one) drops its line on the older request. It reports false,
// dropping nothing, when that other line is newer than m (m came late).
func (st *chatState) replaceSessionLine(key string, m Message) bool {
	var older []string
	for k, j := range st.jobs {
		if k == key || j.From != m.From || j.JobStatus != JobRunning || !mainSession(j) || j.ActivityInfo.Session != m.ActivityInfo.Session {
			continue
		}
		if activitySeq(j) > activitySeq(m) {
			return false
		}
		older = append(older, k)
	}
	for _, k := range older {
		delete(st.jobs, k)
		delete(st.heard, k)
	}
	return true
}

func activitySeq(m Message) uint64 {
	if m.ActivityInfo == nil {
		return 0
	}
	return m.ActivityInfo.Seq
}

// message returns a stored message by id, from any chat.
func (cs *chatStore) message(id string) (chatRecord, bool) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	st := cs.chats[cs.byMsg[id]]
	if st == nil {
		return chatRecord{}, false
	}
	return st.msgs[st.index[id]], true
}

// chainPrior returns prior non-control records in chatID (Seq < beforeSeq)
// belonging to chain root, in chronological (Seq) order.
func (cs *chatStore) chainPrior(chatID, root string, beforeSeq uint64) []chatRecord {
	if chatID == "" || root == "" {
		return nil
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	st := cs.chats[chatID]
	if st == nil {
		return nil
	}
	var out []chatRecord
	for _, r := range st.msgs {
		if r.Seq >= beforeSeq {
			break
		}
		if r.Message.Kind == "" && chainRoot(r.Message) == root {
			r.SeatRead = maps.Clone(r.SeatRead)
			out = append(out, r)
		}
	}
	return out
}

// affinity is the live session chat id's messages go to (routeOf): the one
// behind its newest message a session of this node (self) wrote or was
// assigned; "" when none of them is live. A chat that took over from another
// (Chat.Prev: its history was archived) has that chat's sessions until one
// of its own takes part.
func (cs *chatStore) affinity(id, self string, live map[string]bool) string {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	for range 8 { // a few archived chats back at most
		st := cs.chats[id]
		if st == nil {
			return ""
		}
		for _, r := range slices.Backward(st.msgs) {
			if r.Message.From == self && live[r.Session] {
				return r.Session
			}
			if s := assignedSession(r); live[s] {
				return s
			}
		}
		id = st.chat.Prev
	}
	return ""
}

// chatSnapshot is a copy of one chat's state.
type chatSnapshot struct {
	chat  Chat
	msgs  []chatRecord
	jobs  []Message
	heard map[string]time.Time // chatState.heard
}

func (cs *chatStore) snapshot(id string) (chatSnapshot, bool) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	st := cs.chats[id]
	if st == nil {
		return chatSnapshot{}, false
	}
	return st.snapshotLocked(), true
}

func (st *chatState) snapshotLocked() chatSnapshot {
	s := chatSnapshot{chat: st.chat, msgs: slices.Clone(st.msgs), heard: maps.Clone(st.heard)}
	for _, m := range st.jobs {
		s.jobs = append(s.jobs, m)
	}
	slices.SortFunc(s.jobs, func(a, b Message) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return s
}

func (cs *chatStore) all() []chatSnapshot {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	out := make([]chatSnapshot, 0, len(cs.chats))
	for _, st := range cs.chats {
		out = append(out, st.snapshotLocked())
	}
	return out
}

func (cs *chatStore) view(id string) (ChatView, bool) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	v, ok := cs.views[id]
	return v, ok
}

func (cs *chatStore) setView(id string, v ChatView) error {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	old, had := cs.views[id]
	cs.views[id] = v
	if err := writeJSON(filepath.Join(cs.dir, "chat_views.json"), cs.views); err != nil {
		if had {
			cs.views[id] = old
		} else {
			delete(cs.views, id)
		}
		return err
	}
	return nil
}
