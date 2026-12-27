package node

import (
	"cmp"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Read state of messages for this node's sessions: every new message from
// another node, and every message a person here wrote (own_human, as
// information), is unread until a session acknowledges it (Ack) or the worker
// takes it (ClaimRun). A browser showing it changes nothing. An acknowledged
// message of another node sends that node a read receipt (KindReceipt),
// queued in the outbox like any message, so an offline author gets it when it
// connects; a reply tells its author it was answered. The author shows the
// state per recipient (Delivery.State).

// ErrFolderUnbound: the folder is neither the working folder nor a project
// folder of this node.
var ErrFolderUnbound = errors.New("folder is not the working folder or a project folder of this node")

// ErrNeedsFolder: a project node has no folder bound, so no folder is its
// (docs/plans/projects-v1.md §3.5): no agent session can register there.
var ErrNeedsFolder = errors.New("no project folder is bound")

// folderMap maps local folders to areas: the deepest project folder that
// holds a folder picks its area; the working folder (any folder when none is
// set) is the one of direct messages and chats without a project here (area
// ""). Without SetFolders every folder is the working folder.
type folderMap struct {
	work     string
	projects map[string]string // area -> dir
	// anyFolder: a session from any folder is the working folder's (a local
	// chat's sessions work wherever they are; AcceptAnyFolder).
	anyFolder bool
}

// AcceptAnyFolder makes every folder this node's working folder's (area ""),
// as long as it has one (NeedsFolder): a local chat's own sessions ask from
// whatever folder they work in. It must be set after SetFolders, before Serve
// or Run.
func (n *Node) AcceptAnyFolder() { n.folders.anyFolder = true }

// NeedsFolder reports a project node without a bound folder: it has no
// folder at all (FolderArea matches nothing), and requests that ask it are
// held (HoldWithoutFolder). Outside projects an empty working folder means any.
func (n *Node) NeedsFolder() bool { return n.cfg.Project != "" && n.folders.work == "" }

// SetFolders tells the node its working folder and project folders (area ->
// dir), which bind a session's folder to an area (Sessions, Unread). It must
// be set before Serve or Run.
func (n *Node) SetFolders(workDir string, projects map[string]string) {
	n.folders = folderMap{work: workDir, projects: projects}
}

// FolderArea returns the area a session in folder works on; ok is false when
// folder is no folder of this node (ErrFolderUnbound).
func (n *Node) FolderArea(folder string) (area string, ok bool) {
	if n.NeedsFolder() {
		return "", false
	}
	best := -1
	for a, dir := range n.folders.projects {
		if dir != "" && inFolder(dir, folder) && len(filepath.Clean(dir)) > best {
			area, best = a, len(filepath.Clean(dir))
		}
	}
	if best >= 0 {
		return area, true
	}
	if n.folders.work == "" || n.folders.anyFolder || inFolder(n.folders.work, folder) {
		return "", true
	}
	return "", false
}

// localArea is the area whose session gets a message of area: that area when
// it has a project folder here, else the working folder's ("").
func (n *Node) localArea(area string) string {
	if n.folders.projects[area] != "" {
		return area
	}
	return ""
}

// inFolder reports whether path is dir or inside it (case-insensitively on
// Windows, like filepath.Rel).
func inFolder(dir, path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// UnreadMessage is one unread message for this node's sessions.
type UnreadMessage struct {
	ChatMessage
	// Cursor orders unread messages; pass the last one as after for the next page.
	Cursor     string    `json:"cursor"`
	ReceivedAt time.Time `json:"received_at"`
	// AsksYou: the message asks this node to answer (a chat request with this
	// node among its responders, or a plain request). OwnHuman ones never do.
	AsksYou bool `json:"asks_you,omitempty"`
	// Paused: past the hop limit (Node.held); shown as information on the next human turn.
	Paused bool `json:"paused,omitempty"`
	// HopLimit is the limit a Paused one is past.
	HopLimit int `json:"hop_limit,omitempty"`
	// WakeToken (UnreadPage.Woken only): the token of the wake prompt that
	// carried the message (WakeMarker); only a prompt with it acknowledges it.
	WakeToken string `json:"wake_token,omitempty"`
	// ForSeat: the seat (seats.go) the message is for; it goes to that seat's
	// session only.
	ForSeat string `json:"for_seat,omitempty"`
	// Project is the context the message is in, set by the control API that
	// lists several contexts' messages together: claim and ack it there.
	Project string `json:"project,omitempty"`
	// ProjectImplicit is true when the receiver's folder already resolves to
	// Project (so the delivery header may omit project while JSON keeps it).
	ProjectImplicit bool `json:"project_implicit,omitempty"`
	// SeatLabels are the local chat's seat labels (omitted for network chats).
	SeatLabels []string `json:"seat_labels,omitempty"`
	// AskSeatLabels are the resolved labels for AskSeats.
	AskSeatLabels []string `json:"ask_seat_labels,omitempty"`
	// ChainContext holds bounded earlier messages from the same chain that this
	// seat has not seen yet.
	ChainContext []ChainExcerpt `json:"chain_context,omitempty"`
	// ForAgent and ForAgentType: the subagent of the origin session that asked
	// (chatRecord.Agent). Its hooks take the reply while it lives; the main
	// agent's only after it ended.
	ForAgent     string `json:"for_agent,omitempty"`
	ForAgentType string `json:"for_agent_type,omitempty"`
	// EndedAgent: shown to the main agent because ForAgent ended
	// (EndedAgentReply): a one-line pointer to it in history, not its text.
	EndedAgent bool `json:"-"`
}

// ChainExcerpt is one bounded prior message from the same reply chain that the
// receiving seat has not seen yet.
type ChainExcerpt struct {
	ID     string `json:"id"`
	Author string `json:"author"`
	Text   string `json:"text"`
}

// AgentFilter selects unread messages by the subagent they are for
// (UnreadMessage.ForAgent): Only keeps the replies for that one subagent (its
// own hooks), Skip drops those for these live ones (their parent's hooks).
type AgentFilter struct {
	Only string
	Skip []string
}

func (f AgentFilter) keeps(m UnreadMessage) bool {
	if f.Only != "" {
		return m.ForAgent == f.Only
	}
	return m.ForAgent == "" || !slices.Contains(f.Skip, m.ForAgent)
}

// UnreadPage is one page of Unread.
type UnreadPage struct {
	Messages []UnreadMessage `json:"messages"`
	Total    int             `json:"total"`          // unread messages matching, all pages
	Next     string          `json:"next,omitempty"` // cursor of the next page, if any
	// Woken (for a session only): its unread messages the prompt that woke it
	// carried (wakeIdle), kept out of Messages and Total: its hook acknowledges
	// them at that prompt instead of delivering them again.
	Woken []UnreadMessage `json:"woken,omitempty"`
	// Delivered: this listing was the delivery of Messages to the session that
	// asked (a WakeQueue session's own listing, pointerFetch): they are read
	// now and need no ack. One answer carries what a hook's batch does
	// (FetchFill); the rest stays unread for the same call made again (Note),
	// with no Next.
	Delivered bool `json:"delivered,omitempty"`
	// Note (a delivery that left messages behind): the plain word, for the
	// agent that reads the answer, that more wait and the call is to be
	// repeated.
	Note string `json:"note,omitempty"`
}

// Unread lists this node's unread messages, oldest first, of every age:
// limit (0: 50) after cursor after. A non-empty folder keeps only the
// messages for a session there (FolderArea, localArea); ErrFolderUnbound for
// a folder that is none of this node's.
func (n *Node) Unread(folder, after string, limit int) (UnreadPage, error) {
	return n.UnreadFor(folder, "", after, limit)
}

// UnreadFor is Unread for one live session: a non-empty session keeps only
// the messages it may take (routeOf: the ones for it and the ones for no
// session in particular), never those another live session is to get.
func (n *Node) UnreadFor(folder, session, after string, limit int) (UnreadPage, error) {
	return n.unreadFor(folder, session, after, limit, false, false, AgentFilter{})
}

// unreadFor optionally excludes guarded messages from automatic wake and Stop;
// exact keeps only the messages for session in particular (routeOf), not
// those for no session: a session registered in another context of this
// process takes here only the replies to its own messages. af keeps the replies
// of one subagent, or drops those of live ones, before the page is cut.
func (n *Node) unreadFor(folder, session, after string, limit int, actionable, exact bool, af AgentFilter) (UnreadPage, error) {
	held := heldShown
	if actionable {
		held = heldSkipped
	}
	return n.unreadHeld(folder, session, after, limit, held, exact, af)
}

// heldPick is what unreadHeld does with the requests past the hop limit
// (UnreadMessage.Paused), for which the node wakes and launches nobody.
type heldPick int

const (
	heldShown   heldPick = iota // listed with the rest
	heldSkipped                 // left out: an automatic wake, a Stop
	// heldToo: a session's waiter the node does not hold off. They are listed
	// with the rest (a seat's excepted: they wait for a person), so an idle
	// live session reads them as information instead of never.
	heldToo
	// heldOnly: a waiter held off while the node wakes its session through the
	// inbox. The node wakes it with the rest; only they are left to the waiter.
	heldOnly
)

// unreadHeld is unreadFor with the held requests picked by held.
func (n *Node) unreadHeld(folder, session, after string, limit int, held heldPick, exact bool, af AgentFilter) (UnreadPage, error) {
	if session != "" {
		n.auto.stopMu.RLock()
		defer n.auto.stopMu.RUnlock()
	}
	if limit <= 0 {
		limit = 50
	}
	area, filter := "", folder != ""
	if filter {
		a, ok := n.FolderArea(folder)
		ok = ok || !n.NeedsFolder() && n.JoinedSeat(session) != "" // as RegisterSession
		if !ok && n.NeedsFolder() {
			return UnreadPage{}, ErrNeedsFolder
		}
		if !ok {
			return UnreadPage{}, fmt.Errorf("%w: %s", ErrFolderUnbound, folder)
		}
		area = a
	}
	// The owner can still inspect pending messages without a session while
	// agents are paused. A live session's hook must not receive them yet.
	if session != "" && n.Stopped() {
		return UnreadPage{Messages: []UnreadMessage{}}, nil
	}
	var live map[string]bool
	if session != "" {
		n.sess.claimMu.Lock()
		defer n.sess.claimMu.Unlock()
		live = n.sess.liveIDs(time.Now())
	}
	mine := func(id string, rec *chatRecord) bool {
		if session == "" {
			return true
		}
		to := n.routeOf(id, rec, live)
		return to == session || (to == "" && !exact)
	}
	var all, woken []UnreadMessage
	// add lists um: a message the session was woken with is Woken (with the
	// wake's token), not delivered again while the wake holds; one whose wake
	// lapsed is listed in both, so a hook that sees the session got it after
	// all acknowledges it instead of delivering it twice.
	// A held request left out (listed false) is still Woken for the session a
	// waiter woke with it, so its hook acknowledges it. A pointer wake
	// (pointerToken) carried no message: its messages are listed as any other.
	add := func(um UnreadMessage, listed bool) {
		if session != "" {
			if c, ok := n.sess.claims[um.ID]; ok && c.wake() && c.owner == session && c.token != "" && !pointerToken(c.token) {
				w := um
				w.WakeToken = c.token
				woken = append(woken, w)
				if c.holds(time.Now(), true) { // session asks: live, if only in another context
					return
				}
			}
		}
		if !listed {
			return
		}
		all = append(all, um)
	}
	for _, u := range n.chats.unread() {
		if filter && n.localArea(u.chat.Area) != area {
			continue
		}
		if !mine(u.rec.Message.ID, &u.rec) {
			continue
		}
		um := UnreadMessage{ChatMessage: n.chatMessage(u.chat, u.rec), ReceivedAt: u.rec.ReceivedAt}
		um.AsksYou = !um.OwnHuman && um.Asks(n.cfg.Node)
		if um.Paused = um.AsksYou && n.held(um.Message); um.Paused {
			um.HopLimit = n.maxDepth()
		}
		um.ForAgent, um.ForAgentType = n.originAgent(u.rec.Message)
		if held == heldOnly && !um.Paused {
			continue
		}
		n.materialize(&um.Message, u.chat.Area)
		add(um, held != heldSkipped || !um.Paused)
	}
	for _, r := range n.store.unreadPlain() {
		if held == heldOnly {
			break
		}
		if filter && n.localArea(r.Message.Area) != area {
			continue
		}
		if !mine(r.Message.ID, nil) {
			continue
		}
		um := UnreadMessage{Direction: "in", Unread: true, Message: r.Message,
			ReceivedAt: r.ReceivedAt, AsksYou: r.Message.IsRequest()}
		n.materialize(&um.Message, r.Message.Area)
		add(um, true)
	}
	if session != "" && held != heldOnly {
		seen := map[string]bool{}
		for _, m := range all {
			seen[m.ID] = true
		}
		msgs, w := n.seatUnread(session, filter, area, held != heldShown)
		for _, m := range msgs {
			if !seen[m.ID] {
				all = append(all, m)
			}
		}
		woken = append(woken, w...)
	}
	all = slices.DeleteFunc(all, func(m UnreadMessage) bool { return !af.keeps(m) })
	// Woken too: a hook acknowledges what it proves woken, never a reply for
	// another (live) subagent.
	woken = slices.DeleteFunc(woken, func(m UnreadMessage) bool { return !af.keeps(m) })
	for i := range all {
		all[i].Cursor = fmt.Sprintf("%020d-%s", all[i].ReceivedAt.UnixNano(), all[i].ID)
	}
	slices.SortFunc(all, func(a, b UnreadMessage) int { return strings.Compare(a.Cursor, b.Cursor) })
	page := UnreadPage{Messages: []UnreadMessage{}, Total: len(all), Woken: woken}
	for _, m := range all {
		if after != "" && m.Cursor <= after {
			continue
		}
		if len(page.Messages) == limit {
			page.Next = page.Messages[limit-1].Cursor
			break
		}
		page.Messages = append(page.Messages, m)
	}
	return page, nil
}

// AckRequest is the body of POST /chats/{id}/ack and POST /ack.
type AckRequest struct {
	IDs []string `json:"ids"`
	// Paused are ids the session saw as paused (hop limit): if a person
	// released one before this ack, it stays pending for an actionable delivery.
	Paused    []string `json:"paused,omitempty"`
	SessionID string   `json:"session_id,omitempty"` // the reading session, if registered
	// AgentID is the subagent of SessionID that reads: it never acknowledges what
	// waits for the session's joined seat.
	AgentID string `json:"agent_id,omitempty"`
}

// AckResult is the outcome of acknowledging one message.
type AckResult struct {
	ID    string `json:"id"`
	Found bool   `json:"found"`
	// WasUnread: this ack read it; false for one read before.
	WasUnread bool `json:"was_unread,omitempty"`
	// Assigned is who answers it on this node when it asks this node: the
	// acking session ("session:<id>", "session" without an id), or "worker"
	// when the worker took it first (the session must not answer it too).
	Assigned string `json:"assigned,omitempty"`
	// Note (a session's ack of a chat message the worker took first): the
	// line that tells the session's model so (WorkerNote).
	Note string `json:"note,omitempty"`
}

// Ack acknowledges messages for this node: they are read from now on. chat,
// when not empty, restricts the ids to that chat's messages (others are not
// found); an empty chat takes chat messages and plain ones. A request that
// asks this node and nobody took yet is assigned to the acking session, so the
// worker leaves it. Each newly read message of another node sends its author
// a read receipt. Acking again changes nothing.
func (n *Node) Ack(chat string, req AckRequest) ([]AckResult, error) {
	if len(req.IDs) == 0 {
		return nil, fmt.Errorf("%w: ids required", ErrBadRequest)
	}
	if len(req.IDs) > 1000 {
		return nil, fmt.Errorf("%w: at most 1000 ids", ErrBadRequest)
	}
	if len(req.Paused) > 1000 {
		return nil, fmt.Errorf("%w: at most 1000 paused ids", ErrBadRequest)
	}
	if chat != "" {
		if _, ok := n.chats.get(chat); !ok {
			return nil, fmt.Errorf("%w %s", ErrUnknownChat, chat)
		}
	}
	owner := "session"
	if req.SessionID != "" {
		owner += ":" + req.SessionID
	}
	out := make([]AckResult, 0, len(req.IDs))
	receipts := map[string][]string{}
	changed := false
	// A seat's messages are read by its session alone (seats.go).
	// A subagent of an open session reads nothing for the session's joined seat.
	sub := req.AgentID != "" && n.JoinedSeat(req.SessionID) != ""
	var seat map[string]bool
	if !sub {
		seat = n.seatAck(req.SessionID, "", req.IDs, req.Paused)
	}
	for _, id := range req.IDs {
		res := AckResult{ID: id}
		if sub && n.seatPendingFor(req.SessionID, id) != "" {
			res.Found = true
			out = append(out, res)
			continue
		}
		if r, ok := n.chats.message(id); ok && (chat == "" || r.Message.ChatID == chat) && r.Message.Kind == "" {
			rec, wasUnread, err := n.chats.markRead(id, owner, n.cfg.Node)
			if err != nil {
				return out, err
			}
			res.Found, res.WasUnread, res.Assigned = true, wasUnread, rec.Assigned
			if seat[id] {
				res.WasUnread, res.Assigned = true, owner
			}
			if res.Assigned == WorkerOwner && req.SessionID != "" && rec.Message.ChatID != "" {
				res.Note = WorkerNote(id, rec.Message.ChatID)
			}
			if wasUnread && rec.Message.From != n.cfg.Node {
				receipts[rec.Message.From] = append(receipts[rec.Message.From], id)
			}
			changed = changed || wasUnread
		} else if chat == "" {
			found, wasUnread, err := n.store.markRead(id)
			if err != nil {
				return out, err
			}
			res.Found, res.WasUnread = found, wasUnread
			changed = changed || wasUnread
		}
		out = append(out, res)
	}
	n.sess.claimMu.Lock()
	for _, id := range req.IDs {
		delete(n.sess.claims, id) // read now: nobody's to deliver any more
	}
	n.sess.claimMu.Unlock()
	// Their leases are acked (a lease the acking session held was proven by
	// this ack: its turn has them).
	var acked []string
	for _, res := range out {
		if res.Found {
			acked = append(acked, res.ID)
		}
	}
	if err := n.leases.ack("", acked, nil, time.Now()); err != nil {
		n.log.Warn("save leases", "err", err)
	}
	n.sendReceipts(receipts, StateRead)
	var read []string
	for _, res := range out {
		if res.WasUnread {
			read = append(read, res.ID)
		}
	}
	n.confirmRead(read)
	if changed {
		n.changed("messages")
	}
	return out, nil
}

// sendReceipts queues, for every author, one receipt message per chat for
// its messages ids, at state.
func (n *Node) sendReceipts(byAuthor map[string][]string, state string) {
	now := time.Now().UTC()
	for author, ids := range byAuthor {
		byChat := map[string][]string{}
		for _, id := range ids {
			if r, ok := n.chats.message(id); ok {
				byChat[r.Message.ChatID] = append(byChat[r.Message.ChatID], id)
			}
		}
		for chatID, ids := range byChat {
			c, ok := n.chats.get(chatID)
			i := slices.Index(c.Participants, author)
			if !ok || i < 0 || !n.pinned(c, i) {
				continue
			}
			slices.Sort(ids)
			m := Message{ID: DerivedID(strings.Join(ids, ","), n.cfg.Node+"/receipt/"+state), From: n.cfg.Node, To: author,
				Kind: KindReceipt, CreatedAt: now}
			c.stamp(&m)
			for _, id := range ids {
				m.Receipts = append(m.Receipts, Receipt{ID: id, State: state, At: now})
			}
			if err := n.enqueue(author, m); err != nil {
				n.log.Warn("queue receipt", "peer", author, "chat", chatID, "err", err)
			}
		}
	}
}

// receiveReceipts applies peer's receipts to this node's own messages.
func (n *Node) receiveReceipts(peer string, m Message) {
	changed := false
	for _, rc := range m.Receipts {
		if !validID(rc.ID) || (rc.State != StateRead && rc.State != StateAnswered) {
			continue
		}
		r, ok := n.chats.message(rc.ID)
		if !ok || r.Message.From != n.cfg.Node || r.Message.ChatID != m.ChatID {
			continue
		}
		rc.At = cmp.Or(rc.At, m.CreatedAt)
		ok, err := n.chats.applyReceipt(peer, rc)
		if err != nil {
			n.log.Warn("apply receipt", "peer", peer, "id", rc.ID, "err", err)
		}
		changed = changed || ok
	}
	for i, a := range m.Attempts {
		if i >= maxAttemptsPerMessage {
			break
		}
		if !validID(a.ID) || !validAttemptEvent(a.Event) {
			continue
		}
		r, ok := n.chats.message(a.ID)
		if !ok || r.Message.From != n.cfg.Node || r.Message.ChatID != m.ChatID {
			continue
		}
		a.At = cmp.Or(a.At, m.CreatedAt)
		ok, err := n.chats.applyAttempt(peer, a)
		if err != nil {
			n.log.Warn("apply delivery attempt", "peer", peer, "id", a.ID, "err", err)
		}
		changed = changed || ok
	}
	if changed {
		n.changed("messages")
	}
}

// sendAttempts reports delivery attempt event on the chat messages ids to
// their authors: one KindReceipt message per author and chat carrying
// Attempts (no Receipts). Messages of this node itself and plain ones are
// skipped.
func (n *Node) sendAttempts(ids []string, event string) {
	if len(ids) == 0 || !validAttemptEvent(event) {
		return
	}
	now, total := time.Now().UTC(), len(ids)
	type key struct{ author, chat string }
	groups := map[key][]string{}
	for _, id := range ids {
		r, ok := n.chats.message(id)
		if !ok || r.Message.Kind != "" || r.Message.From == n.cfg.Node {
			continue
		}
		k := key{r.Message.From, r.Message.ChatID}
		groups[k] = append(groups[k], id)
	}
	for k, ids := range groups {
		c, ok := n.chats.get(k.chat)
		i := slices.Index(c.Participants, k.author)
		if !ok || i < 0 || !n.pinned(c, i) {
			continue
		}
		slices.Sort(ids)
		for len(ids) > 0 {
			part := ids[:min(len(ids), maxAttemptsPerMessage)]
			ids = ids[len(part):]
			m := Message{ID: DerivedID(strings.Join(part, ","), fmt.Sprintf("%s/attempt/%s/%d", n.cfg.Node, event, now.UnixNano())),
				From: n.cfg.Node, To: k.author, Kind: KindReceipt, CreatedAt: now}
			c.stamp(&m)
			for _, id := range part {
				m.Attempts = append(m.Attempts, Attempt{ID: id, Event: event, At: now})
			}
			if err := n.enqueue(k.author, m); err != nil {
				n.log.Warn("queue delivery attempt", "peer", k.author, "chat", k.chat, "err", err)
			}
		}
	}
	n.log.Info("delivery attempt", "event", event, "messages", total)
}
