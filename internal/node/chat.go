package node

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/UberMorgott/agent-link/internal/config"
)

// CapChat: takes part in chats (Message.ChatID and the chat_open/chat_close
// kinds). Chat messages go only to peers that announce it.
const CapChat = "chat-v1"

// Chat errors.
var (
	// ErrUnknownChat: no chat with that id is known here.
	ErrUnknownChat = errors.New("unknown chat")
	// ErrUnknownMessage: no chat message with that id is known here.
	ErrUnknownMessage = errors.New("unknown message")
	// ErrChatClosed: the chat is closed; continuing the topic takes a new chat.
	ErrChatClosed = errors.New("chat is closed")
	// ErrNoChatSupport: a participant is not connected with chat support now.
	ErrNoChatSupport = errors.New("participant is not connected with chat support")
	// ErrBadParticipants: a chat needs at least one other known member, and
	// only participants other than the author can be asked.
	ErrBadParticipants = errors.New("invalid chat participants")
	// ErrLegacyChat: a virtual chat built from pre-chat history cannot take
	// messages of its own (sending to it continues it in a real chat).
	ErrLegacyChat = errors.New("history from before chats")
	// ErrNotChatOwner: only a chat's owner changes its participants.
	ErrNotChatOwner = errors.New("only the chat's owner changes its participants")
)

// CapChatMembers: applies KindChatMembers, so a standalone project chat's
// participants may change. A connected participant without it blocks a change.
const CapChatMembers = "chat-members-v1"

// Chat is one conversation with a fixed set of participants (sorted, this node
// included). Changing who takes part takes a new chat. Area is fixed at
// creation and picks the project the participants' agents work in. A chat is
// open until a participant closes it; a closed chat never opens again.
type Chat struct {
	ID           string    `json:"id"`
	Participants []string  `json:"participants"`
	Area         string    `json:"area,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	CloseID      string    `json:"close_id,omitempty"`
	ClosedBy     string    `json:"closed_by,omitempty"`
	ClosedAt     time.Time `json:"closed_at,omitzero"`
	// Gen is the generation of a keyed chat (0 for the first one and for the
	// random-id chats of v0.5).
	Gen uint32 `json:"gen,omitempty"`
	// Project is the project id of a chat in a project node; "" in the
	// legacy network.
	Project string `json:"project,omitempty"`
	// Mode is ChatModeProject for a standalone project chat, "" otherwise.
	Mode string `json:"mode,omitempty"`
	// ParticipantIDs pins each of Participants (same order) to a node id in
	// project chats.
	ParticipantIDs []string `json:"participant_ids,omitempty"`
	// Owner is who made a standalone project chat: only it changes the
	// participants (SetChatMembers), each change a higher Rev. "" for chats
	// made before members could change: the open message's author then.
	Owner string `json:"owner,omitempty"`
	Rev   uint32 `json:"rev,omitempty"`
	// Joined is, per participant added after the chat began, this node's last
	// Seq before it joined: it never gets (nor is shown as owed) older
	// messages. Local only.
	Joined map[string]uint64 `json:"joined,omitempty"`
	// Prev is, in a project, the chat this one took over from (its history
	// went to the archive): live sessions of that chat follow it here
	// (chatStore.affinity). Local only, never sent.
	Prev string `json:"prev,omitempty"`
}

// ChatModeProject marks a standalone project chat (Chat.Mode, Message.ChatMode).
const ChatModeProject = "project"

// Closed reports whether a participant closed the chat.
func (c Chat) Closed() bool { return c.CloseID != "" }

// Keyed reports whether c is the chat of its conversation key and generation
// (KeyedChatID, ProjectChatID in a project), not a random-id chat of an older
// version or a standalone project chat.
func (c Chat) Keyed() bool {
	if c.Project != "" {
		return c.Mode == "" && len(c.ParticipantIDs) == len(c.Participants) &&
			c.ID == ProjectChatID(c.Project, c.Participants, c.ParticipantIDs, c.Gen)
	}
	return c.ID == KeyedChatID(c.Area, c.Participants, c.Gen)
}

// key is c's conversation key: the pinned members in a project, else the
// area and the participants.
func (c Chat) key() string {
	if c.Project != "" {
		return projectChatKey(c.Project, c.Participants, c.ParticipantIDs)
	}
	return chatKey(c.Area, c.Participants)
}

// stamp puts c's envelope fields on m, a message of c.
func (c Chat) stamp(m *Message) {
	m.ChatID, m.Participants, m.Area, m.ChatGen = c.ID, c.Participants, c.Area, c.Gen
	m.ParticipantIDs, m.ChatMode = c.ParticipantIDs, c.Mode
	m.ChatOwner, m.ChatRev = c.Owner, c.Rev
}

// owes reports whether participant p of c is due message seq: not when p
// joined after it.
func (c Chat) owes(p string, seq uint64) bool { return seq > c.Joined[p] }

// chatKey is the conversation key K of an area and a sorted participant list.
func chatKey(area string, parts []string) string { return area + "\x00" + strings.Join(parts, ",") }

// projectChatKey is the conversation key of a project's keyed chat: the
// project and its members as sorted name@nodeid entries, so a member who
// re-joins with a new node id starts new conversations.
func projectChatKey(pid string, parts, ids []string) string {
	members := make([]string, len(parts))
	for i, p := range parts {
		if i < len(ids) {
			members[i] = p + "@" + ids[i]
		}
	}
	slices.Sort(members)
	return pid + "\x00" + strings.Join(members, ",")
}

// ProjectChatID is KeyedChatID in a project: the id of generation gen of the
// one chat of the participants, pinned to their node ids (ids, aligned with
// the sorted parts). Ids of equal names differ between projects.
func ProjectChatID(pid string, parts, ids []string, gen uint32) string {
	return DerivedID("agentlink-chat-v3/"+projectChatKey(pid, parts, ids), strconv.FormatUint(uint64(gen), 10))
}

// KeyedChatID is the id of generation gen of the one chat of area and the
// sorted participants (this node included): every node computes the same id,
// so two nodes that start the conversation at once get one chat. A person's
// close starts the next generation.
func KeyedChatID(area string, parts []string, gen uint32) string {
	return DerivedID("agentlink-chat-v2\x00"+chatKey(area, parts), strconv.FormatUint(uint64(gen), 10))
}

// ChatView is this node's view of a legacy chat (local history): archived when
// a side closed it (By), up to At; a later message brings it back. A real chat
// is archived exactly when it is closed.
type ChatView struct {
	Archived bool      `json:"archived"`
	At       time.Time `json:"at,omitzero"`
	By       string    `json:"by,omitempty"`
}

// Delivery is where one copy of an outbound chat message is. Status is the
// transport: "queued" until the peer ACKs it, then "sent". State is the
// recipient's progress: queued, delivered, read, answered (State* constants),
// At when it reached the read or answered state.
type Delivery struct {
	Peer   string    `json:"peer"`
	Status string    `json:"status"`
	State  string    `json:"state"`
	At     time.Time `json:"at,omitzero"`
	// Attempts are what the recipient node did to get the message seen by an
	// agent session (wake, open a session, or why it could not), oldest first;
	// Attempt is the latest event. Peers that report none leave both empty.
	Attempts []Attempt `json:"attempts,omitempty"`
	Attempt  string    `json:"attempt,omitempty"`
}

// ChatMessage is one message of a chat as listed by the chat API: one entry
// per message id, however many peers it went to. Seq is this node's order.
type ChatMessage struct {
	Seq       uint64     `json:"seq"`
	Direction string     `json:"direction"`          // "in" or "out"
	Held      bool       `json:"held,omitempty"`     // deprecated: always false; kept for API compatibility
	Delivery  []Delivery `json:"delivery,omitempty"` // out only
	// SeatDelivery is how it reached the seats it asks (out only).
	SeatDelivery []SeatDelivery `json:"seat_delivery,omitempty"`
	// Unread: this node's sessions have not acknowledged it (see Ack). A
	// browser showing it does not change that.
	Unread bool `json:"unread,omitempty"`
	// OwnHuman: a person on this node wrote it (to the others); it is unread
	// for this node's sessions as information only, never a request.
	OwnHuman bool `json:"own_human,omitempty"`
	// Assigned: who on this node answers it ("worker", "session:<id>").
	Assigned string `json:"assigned,omitempty"`
	// NeedsHuman: unread, and the session it waited for (OrphanedSession)
	// ended or expired. No other session takes it by itself: a person reads it
	// or hands it to a live session (POST /reassign, agentlink chat reassign).
	NeedsHuman      bool   `json:"needs_human,omitempty"`
	OrphanedSession string `json:"orphaned_session,omitempty"`
	Message
}

// JobActivity is a job a participant runs or queues for a chat request.
type JobActivity struct {
	ReplyTo      string         `json:"reply_to"`
	JobStatus    string         `json:"job_status"`
	Activity     string         `json:"activity,omitempty"`
	ActivityInfo *ActivityState `json:"activity_info,omitempty"`
	HoldReason   string         `json:"hold_reason,omitempty"` // held only
	UpdatedAt    time.Time      `json:"updated_at"`            // the author's clock
	// HeardAt is when this node last heard of the job, by its own clock.
	HeardAt time.Time `json:"heard_at,omitzero"`
	// Stale: the participant is disconnected, so this may be over.
	Stale bool `json:"stale,omitempty"`
}

// ActivityExpire: a running job this node has heard nothing of for this long
// is shown no more. A worker re-sends its activity every two minutes and a
// live session reports every tool call, so only a crashed, cut off or
// finished-without-telling one (an older peer's session that ended without its
// idle status) goes quiet that long.
const ActivityExpire = 10 * time.Minute

// ParticipantState is one participant of a chat as this node sees it.
type ParticipantState struct {
	Name      string `json:"name"`
	Self      bool   `json:"self,omitempty"`
	Connected bool   `json:"connected"`
	// Compatible is false while the participant is connected without chat
	// support: chat delivery to it waits until it upgrades.
	Compatible bool          `json:"compatible"`
	Queued     int           `json:"queued"` // messages of the chat not yet ACKed by it
	Jobs       []JobActivity `json:"jobs,omitempty"`
	// Held are the requests the participant was asked but will not answer
	// automatically (JobHeld, with HoldReason and HoldText as Activity), until
	// it answers them. They do not make the chat active.
	Held []JobActivity `json:"held,omitempty"`
	// Presence is what the connected participant says of its session for the
	// chat's area (PeerPresence); absent when unknown.
	Presence *AreaPresence `json:"presence,omitempty"`
}

// ChatInfo describes a chat for the chat list and the chat page.
type ChatInfo struct {
	Chat
	Closed   bool `json:"closed"`
	Archived bool `json:"archived"`
	// Removed: the owner took this node out of the standalone project chat;
	// it is archived here and takes no messages.
	Removed bool `json:"removed,omitempty"`
	// Legacy marks a virtual chat built from history before chats: one
	// request with its replies, with one peer. Sending to it continues it in a
	// real chat (continueLegacy); closing it archives it on both sides (on
	// this node only when the peer has no chats), ClosedBy and ClosedAt then
	// say who and when, and Closed stays false.
	Legacy bool   `json:"legacy,omitempty"`
	Peer   string `json:"peer,omitempty"` // legacy only: the other side
	Title  string `json:"title"`          // the first message, shortened
	// Keyed: the one chat of its conversation key (KeyedChatID); a random-id
	// chat of v0.5 is kept as archived history.
	Keyed bool `json:"keyed,omitempty"`
	// Unread counts the messages this node's sessions have not acknowledged.
	Unread int `json:"unread,omitempty"`
	// NeedsHuman counts the unread ones whose session ended
	// (ChatMessage.NeedsHuman).
	NeedsHuman int `json:"needs_human,omitempty"`
	// Count and LastMessage cover messages (kind ""), not control messages.
	Count       int          `json:"count"`
	LastSeq     uint64       `json:"last_seq"`
	LastMessage *ChatMessage `json:"last_message,omitempty"`
	LastAt      time.Time    `json:"last_at"`
	// Active: some participant runs or queues a job for the chat.
	Active  bool               `json:"active"`
	Members []ParticipantState `json:"members"`
}

// legacyPrefix starts the id of a virtual chat: legacy-<root id>-<peer>.
const legacyPrefix = "legacy-"

func legacyChatID(root, peer string) string { return legacyPrefix + root + "-" + peer }

func parseLegacyChatID(id string) (root, peer string, ok bool) {
	rest, ok := strings.CutPrefix(id, legacyPrefix)
	if !ok || len(rest) < 34 || rest[32] != '-' || !validID(rest[:32]) || !config.ValidName(rest[33:]) {
		return "", "", false
	}
	return rest[:32], rest[33:], true
}

// normalizeParticipants sorts and dedupes names and adds this node.
func (n *Node) normalizeParticipants(names []string) ([]string, error) {
	out := slices.Concat([]string{n.cfg.Node}, n.resolveNames(names))
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) < 2 {
		return nil, fmt.Errorf("%w: name at least one other member", ErrBadParticipants)
	}
	return out, nil
}

// splitNames returns the names in names, also comma-separated, trimmed.
func splitNames(names []string) []string {
	var out []string
	for _, s := range names {
		for p := range strings.SplitSeq(s, ",") {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

// CreateChat is EnsureOpenChat for the members in with (names, also
// comma-separated): the open chat of this node, them and area.
func (n *Node) CreateChat(with []string, area string) (ChatInfo, error) {
	parts, err := n.normalizeParticipants(with)
	if err != nil {
		return ChatInfo{}, err
	}
	c, err := n.EnsureOpenChat(parts, area)
	if err != nil {
		return ChatInfo{}, err
	}
	return n.Chat(c.ID)
}

// EnsureOpenChat returns the open chat of conversation key (area, parts):
// parts are all participants, sorted, this node included. It is the keyed
// chat of the key's open generation, created (and announced) when this node
// does not have it yet. Every node computes the same id, so a conversation
// started on two nodes at once is one chat. Every participant must be a known
// member; one connected now without chat support cannot take part
// (ErrNoChatSupport). A disconnected one gets the chat when it connects.
func (n *Node) EnsureOpenChat(parts []string, area string) (Chat, error) {
	if len(parts) < 2 || !slices.IsSorted(parts) || !slices.Contains(parts, n.cfg.Node) ||
		len(slices.Compact(slices.Clone(parts))) != len(parts) {
		return Chat{}, fmt.Errorf("%w: name at least one other member", ErrBadParticipants)
	}
	if area != "" && (!config.ValidName(area) || n.cfg.Project != "") {
		return Chat{}, fmt.Errorf("invalid area %q", area)
	}
	n.ensureMu.Lock()
	defer n.ensureMu.Unlock()
	if n.cfg.Project != "" {
		// A project has one active chat: it is the conversation of any members.
		if c, ok, err := n.projectChatLocked(parts); ok || err != nil {
			return c, err
		}
	}
	proto := Chat{Participants: parts, Area: area, Project: n.cfg.Project, Prev: n.lastChatLocked("")}
	if proto.Project != "" {
		ids, err := n.pinIDs(parts)
		if err != nil {
			return Chat{}, err
		}
		proto.ParticipantIDs = ids
	}
	key := proto.key()
	for {
		gen := n.chats.gen(key)
		id := KeyedChatID(area, parts, gen)
		if proto.Project != "" {
			id = ProjectChatID(proto.Project, parts, proto.ParticipantIDs, gen)
		}
		c, ok := n.chats.get(id)
		if ok && !c.Closed() {
			return c, nil
		}
		if ok { // closed: the generation has moved on (noteGenLocked)
			if n.chats.gen(key) == gen {
				return Chat{}, fmt.Errorf("%w %s", ErrChatClosed, id)
			}
			continue
		}
		var missing []string
		for _, p := range parts {
			if p == n.cfg.Node {
				continue
			}
			n.mu.Lock()
			known := n.known[p] && !n.removedLocked(p)
			n.mu.Unlock()
			if !known {
				return Chat{}, fmt.Errorf("%w %q", ErrUnknownPeer, p)
			}
			if n.Connected(p) && !n.PeerHas(p, CapChat) {
				missing = append(missing, p)
			}
		}
		if len(missing) > 0 {
			return Chat{}, fmt.Errorf("%w: %s", ErrNoChatSupport, strings.Join(missing, ", "))
		}
		c = proto
		c.ID, c.Gen, c.CreatedAt = id, gen, time.Now().UTC()
		if _, err := n.chats.ensure(c); err != nil {
			return Chat{}, err
		}
		open := Message{ID: DerivedID(c.ID, "open"), Kind: KindChatOpen, CreatedAt: c.CreatedAt}
		if err := n.postChat(c, open); err != nil {
			return Chat{}, err
		}
		n.changed("chats")
		return c, nil
	}
}

// NewProjectChat returns the one active chat of this project node with the
// members in with (names, also comma-separated; none for a chat of this node
// alone, whose members come later by SetChatMembers) among its participants
// (projectChatLocked). Only when the project has no active chat is a new
// standalone chat started (Mode ChatModeProject), pinned to their node ids and
// owned by this node. Once archived (closed) a chat never reopens.
func (n *Node) NewProjectChat(with []string) (ChatInfo, error) {
	if n.cfg.Project == "" {
		return ChatInfo{}, ErrNotProject
	}
	parts := slices.Concat([]string{n.cfg.Node}, n.resolveNames(with))
	slices.Sort(parts)
	parts = slices.Compact(parts)
	n.ensureMu.Lock()
	defer n.ensureMu.Unlock()
	c, ok, err := n.projectChatLocked(parts)
	if !ok && err == nil {
		c, err = n.startProjectChatLocked(parts, n.lastChatLocked(""))
	}
	if err != nil {
		return ChatInfo{}, err
	}
	return n.Chat(c.ID)
}

// startProjectChatLocked starts a standalone project chat of parts (sorted,
// this node included), owned by this node and taking over from prev. The
// caller holds n.ensureMu.
func (n *Node) startProjectChatLocked(parts []string, prev string) (Chat, error) {
	for _, p := range parts {
		if p != n.cfg.Node && n.Connected(p) && !n.PeerHas(p, CapChat) {
			return Chat{}, fmt.Errorf("%w: %s", ErrNoChatSupport, p)
		}
	}
	ids, err := n.pinIDs(parts)
	if err != nil {
		return Chat{}, err
	}
	c := Chat{ID: DerivedID("agentlink-chat-v3/"+n.cfg.Project, n.id+"/"+newID()), Participants: parts,
		CreatedAt: time.Now().UTC(), Project: n.cfg.Project, Mode: ChatModeProject, ParticipantIDs: ids, Owner: n.cfg.Node, Prev: prev}
	if _, err := n.chats.ensure(c); err != nil {
		return Chat{}, err
	}
	open := Message{ID: DerivedID(c.ID, "open"), Kind: KindChatOpen, CreatedAt: c.CreatedAt}
	if err := n.postChat(c, open); err != nil {
		return Chat{}, err
	}
	n.changed("chats")
	return c, nil
}

// activeChat reports whether c is an active chat of a project here: open, this
// node a participant, and the chat of its conversation (keyed or standalone),
// not history (chatInfo's Archived).
func (n *Node) activeChat(c Chat) bool {
	return c.Project != "" && !c.Closed() && slices.Contains(c.Participants, n.cfg.Node) &&
		(c.Mode == ChatModeProject || c.Keyed())
}

// newerChat orders chats by creation: the later one, the greater id on a tie,
// wins when a project has two active chats (every node picks the same one).
func newerChat(a, b Chat) bool {
	if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
		return c > 0
	}
	return a.ID > b.ID
}

// activeChatsLocked lists this project node's active chats, the newest first
// (newerChat). There is at most one but for a moment: another node's chat
// just arrived (settleActiveLocked), or data from before the rule
// (MigrateProjectChats). The caller holds n.ensureMu.
func (n *Node) activeChatsLocked() []Chat {
	var out []Chat
	for _, s := range n.chats.all() {
		if n.activeChat(s.chat) {
			out = append(out, s.chat)
		}
	}
	slices.SortFunc(out, func(a, b Chat) int {
		if newerChat(a, b) {
			return -1
		}
		return 1
	})
	return out
}

// lastChatLocked is the chat of this project node, other than except, with
// the newest message stored here: the one a new active chat takes over from
// (Chat.Prev). "" outside projects or with no other chat.
func (n *Node) lastChatLocked(except string) string {
	if n.cfg.Project == "" {
		return ""
	}
	var best string
	var at time.Time
	for _, s := range n.chats.all() {
		if s.chat.ID == except || !slices.Contains(s.chat.Participants, n.cfg.Node) {
			continue
		}
		t := s.chat.CreatedAt
		if len(s.msgs) > 0 {
			t = s.msgs[len(s.msgs)-1].ReceivedAt
		}
		if best == "" || t.After(at) || (t.Equal(at) && s.chat.ID > best) {
			best, at = s.chat.ID, t
		}
	}
	return best
}

// projectChatLocked returns the project's active chat with parts (sorted,
// this node included) among its participants; ok is false when the project
// has none. Members it lacks are added when this node owns the standalone
// chat; otherwise the chat is archived and a new one with everyone takes
// over (rotateLocked). The caller holds n.ensureMu.
func (n *Node) projectChatLocked(parts []string) (c Chat, ok bool, err error) {
	active := n.activeChatsLocked()
	if len(active) == 0 {
		return Chat{}, false, nil
	}
	c = active[0]
	kept := n.stillPinned(c)
	var missing []string
	repin := false // a member now on another node id (it re-joined)
	for _, p := range parts {
		if !slices.Contains(kept, p) {
			missing = append(missing, p)
			repin = repin || slices.Contains(c.Participants, p)
		}
	}
	if len(missing) == 0 {
		return c, true, nil
	}
	if !repin && c.Mode == ChatModeProject && n.chatOwner(c) == n.cfg.Node {
		_, err := n.setChatMembersLocked(c.ID, missing, nil)
		if err == nil {
			c, _ = n.chats.get(c.ID)
			return c, true, nil
		}
		if !errors.Is(err, ErrNoChatSupport) {
			return Chat{}, true, err
		}
	}
	all := slices.Concat(kept, missing)
	slices.Sort(all)
	c, err = n.rotateLocked(c, slices.Compact(all))
	return c, true, err
}

// stillPinned lists c's participants still pinned to the node it was made
// with (pinned): the members a chat that takes over from c keeps.
func (n *Node) stillPinned(c Chat) []string {
	var out []string
	for i, p := range c.Participants {
		if p == n.cfg.Node || n.pinned(c, i) {
			out = append(out, p)
		}
	}
	return out
}

// rotateLocked archives active chat old (closes it for everyone) and starts
// the project's new active chat of parts, which takes over from it. The
// caller holds n.ensureMu.
func (n *Node) rotateLocked(old Chat, parts []string) (Chat, error) {
	for _, p := range parts {
		if p != n.cfg.Node && n.Connected(p) && !n.PeerHas(p, CapChat) {
			return Chat{}, fmt.Errorf("%w: %s", ErrNoChatSupport, p)
		}
	}
	if _, err := n.pinIDs(parts); err != nil { // fail before archiving anything
		return Chat{}, err
	}
	if err := n.closeLocal(old); err != nil {
		return Chat{}, err
	}
	return n.startProjectChatLocked(parts, old.ID)
}

// ArchiveChat moves the history of this project's active chat to the archive
// and opens a fresh, empty active chat with the same members at once: the
// old chat is closed for every participant (its close message, and the new
// chat's open message, tell them), the new one takes over its live sessions.
// id names the chat to archive; "" means the active one. Archiving a chat that
// is not active (already archived) only returns the active chat.
func (n *Node) ArchiveChat(id string) (ChatInfo, error) {
	if n.cfg.Project == "" {
		return ChatInfo{}, ErrNotProject
	}
	n.ensureMu.Lock()
	defer n.ensureMu.Unlock()
	if id != "" {
		if _, ok := n.chats.get(id); !ok {
			return ChatInfo{}, fmt.Errorf("%w %s", ErrUnknownChat, id)
		}
	}
	active := n.activeChatsLocked()
	var c Chat
	switch {
	case len(active) == 0:
		return ChatInfo{}, fmt.Errorf("%w: the project has no active chat", ErrUnknownChat)
	case id != "" && id != active[0].ID:
		c = active[0]
	default:
		var err error
		if c, err = n.rotateLocked(active[0], n.stillPinned(active[0])); err != nil {
			return ChatInfo{}, err
		}
	}
	return n.Chat(c.ID)
}

// settleActiveLocked keeps one active chat in this project: of several, keep
// wins and the others are archived (closed for everyone); keep takes over
// from the newest of them. The caller holds n.ensureMu.
func (n *Node) settleActiveLocked(keep Chat) {
	var prev string
	for _, c := range n.activeChatsLocked() {
		if c.ID == keep.ID {
			continue
		}
		if prev == "" {
			prev = c.ID
		}
		if err := n.closeLocal(c); err != nil {
			n.log.Warn("archive extra project chat", "chat", c.ID, "err", err)
		}
	}
	if cur, _ := n.chats.get(keep.ID); prev != "" && cur.Prev == "" {
		if err := n.chats.setPrev(keep.ID, prev); err != nil {
			n.log.Warn("link project chat", "chat", keep.ID, "err", err)
		}
	}
}

// MigrateProjectChats enforces one active chat per project on data from
// before the rule: of several active chats the one with the newest message
// stays, the others are archived (closed for everyone). Nothing is deleted.
func (n *Node) MigrateProjectChats() {
	if n.cfg.Project == "" {
		return
	}
	n.ensureMu.Lock()
	defer n.ensureMu.Unlock()
	active := n.activeChatsLocked()
	if len(active) < 2 {
		return
	}
	last := n.lastActiveLocked(active)
	n.log.Info("one chat per project: archiving older chats", "keep", last.ID, "archived", len(active)-1)
	n.settleActiveLocked(last)
}

// lastActiveLocked is the chat of chats with the newest message (its creation
// when it has none).
func (n *Node) lastActiveLocked(chats []Chat) Chat {
	best, at := chats[0], time.Time{}
	for i, c := range chats {
		t := c.CreatedAt
		if s, ok := n.chats.snapshot(c.ID); ok && len(s.msgs) > 0 {
			t = s.msgs[len(s.msgs)-1].Message.CreatedAt
		}
		if i == 0 || t.After(at) {
			best, at = c, t
		}
	}
	return best
}

// chatOwner is who owns c: Owner, or for a chat made before owners the author
// of its open message.
func (n *Node) chatOwner(c Chat) string {
	if c.Owner != "" || c.Mode != ChatModeProject {
		return c.Owner
	}
	r, _ := n.chats.message(DerivedID(c.ID, "open"))
	return r.Message.From
}

// SetChatMembers changes who takes part in standalone project chat id: it adds
// the members in add and removes those in remove (names, also comma-separated).
// Only the chat's owner may, and it cannot remove itself. An added member must
// be a project member with a node id, online or not: it gets the change and
// the chat's messages from then on (not the older ones) when it connects. A
// removed one is told, gets nothing more and keeps its copy as archived. A
// connected participant without CapChatMembers blocks the change.
func (n *Node) SetChatMembers(id string, add, remove []string) (ChatInfo, error) {
	n.ensureMu.Lock()
	defer n.ensureMu.Unlock()
	return n.setChatMembersLocked(id, add, remove)
}

// setChatMembersLocked is SetChatMembers; the caller holds n.ensureMu, so two
// changes of one chat never both build on the same participants and Rev.
func (n *Node) setChatMembersLocked(id string, add, remove []string) (ChatInfo, error) {
	c, ok := n.chats.get(id)
	switch {
	case !ok:
		return ChatInfo{}, fmt.Errorf("%w %s", ErrUnknownChat, id)
	case c.Mode != ChatModeProject:
		return ChatInfo{}, fmt.Errorf("%w: only a project chat's participants change", ErrBadParticipants)
	case c.Closed():
		return ChatInfo{}, fmt.Errorf("%w %s", ErrChatClosed, id)
	case n.chatOwner(c) != n.cfg.Node:
		return ChatInfo{}, ErrNotChatOwner
	}
	drop := n.resolveNames(remove)
	if slices.Contains(drop, n.cfg.Node) {
		return ChatInfo{}, fmt.Errorf("%w: the owner cannot remove itself", ErrBadParticipants)
	}
	parts := slices.Concat(slices.DeleteFunc(slices.Clone(c.Participants), func(p string) bool { return slices.Contains(drop, p) }), n.resolveNames(add))
	slices.Sort(parts)
	parts = slices.Compact(parts)
	if slices.Equal(parts, c.Participants) {
		return n.Chat(id)
	}
	var added, removed []string
	for _, p := range parts {
		if !slices.Contains(c.Participants, p) {
			added = append(added, p)
		}
	}
	for _, p := range c.Participants {
		if !slices.Contains(parts, p) {
			removed = append(removed, p)
		}
	}
	for _, p := range slices.Concat(parts, removed) {
		if p != n.cfg.Node && n.Connected(p) && (!n.PeerHas(p, CapChat) || !n.PeerHas(p, CapChatMembers)) {
			return ChatInfo{}, fmt.Errorf("%w: %s", ErrNoChatSupport, p)
		}
	}
	newIDs, err := n.pinIDs(added)
	if err != nil {
		return ChatInfo{}, err
	}
	ids := make([]string, len(parts))
	for i, p := range parts {
		if j := slices.Index(c.Participants, p); j >= 0 && j < len(c.ParticipantIDs) {
			ids[i] = c.ParticipantIDs[j] // a member keeps the node it was pinned to
		} else {
			ids[i] = newIDs[slices.Index(added, p)]
		}
	}
	c.Participants, c.ParticipantIDs, c.Owner, c.Rev = parts, ids, n.cfg.Node, c.Rev+1
	if c, err = n.chats.setMembers(c); err != nil {
		return ChatInfo{}, err
	}
	m := Message{ID: newID(), Kind: KindChatMembers, AuthorKind: AuthorHuman, CreatedAt: time.Now().UTC()}
	if err := n.postChat(c, m); err != nil {
		return ChatInfo{}, err
	}
	m.From = n.cfg.Node
	c.stamp(&m)
	for _, p := range removed { // tells them they are out
		cp := m
		cp.To = p
		if err := n.enqueue(p, cp); err != nil {
			return ChatInfo{}, err
		}
	}
	n.changed("chats")
	return n.Chat(id)
}

// addJoined takes members that just joined the project (new, back after
// leaving, or on a new node) into its active chat when this node owns it:
// whoever joins a project talks in its one chat from then on. A new member is
// added (SetChatMembers); one pinned to its old node takes the chat's rotation
// to a new one with everyone (projectChatLocked). Only a join adds; the owner
// may remove them again and they stay out. The caller holds n.ensureMu from
// before its member table change to after this, so no chat change comes
// between the join and its add (a removal is never undone). A member that
// cannot be added yet (no node id, no chat support) is logged and left out.
func (n *Node) addJoinedLocked(names []string) {
	if n.cfg.Project == "" || len(names) == 0 {
		return
	}
	active := n.activeChatsLocked()
	if len(active) == 0 || active[0].Mode != ChatModeProject || n.chatOwner(active[0]) != n.cfg.Node {
		return
	}
	parts := slices.Concat([]string{n.cfg.Node}, names)
	slices.Sort(parts)
	parts = slices.Compact(parts)
	if c, _, err := n.projectChatLocked(parts); err != nil {
		n.log.Warn("add joined members to the project chat", "chat", active[0].ID, "members", names, "err", err)
	} else if !slices.Equal(c.Participants, active[0].Participants) || c.ID != active[0].ID {
		n.log.Info("joined members added to the project chat", "chat", c.ID, "members", names)
	}
}

// openChatOf returns the open chat of c's conversation: c itself when it is
// an open keyed chat, else the open generation of its key (a closed chat, a
// random-id chat of v0.5). In a project every conversation goes on in the
// project's one active chat (EnsureOpenChat); without one a closed standalone
// chat is ErrChatClosed.
func (n *Node) openChatOf(c Chat) (Chat, error) {
	if c.Project != "" && !n.activeChat(c) && slices.Contains(c.Participants, n.cfg.Node) {
		n.ensureMu.Lock()
		active, ok, err := n.projectChatLocked([]string{n.cfg.Node})
		n.ensureMu.Unlock()
		if ok || err != nil {
			return active, err
		}
	}
	if c.Mode == ChatModeProject {
		if c.Closed() || !slices.Contains(c.Participants, n.cfg.Node) {
			return Chat{}, fmt.Errorf("%w %s", ErrChatClosed, c.ID)
		}
		return c, nil
	}
	if c.Keyed() && !c.Closed() {
		return c, nil
	}
	return n.EnsureOpenChat(c.Participants, c.Area)
}

// CloseChat closes a chat for every participant, which moves it to the
// archive on every node: a chat is archived exactly when it is closed, and
// only people close chats (the app; the control API has no close). Closing a
// closed chat is a no-op. The next message of the conversation opens its next
// generation. Jobs already running finish; their replies are still kept. A
// legacy chat is closed with closeLegacy.
func (n *Node) CloseChat(id string) (ChatInfo, error) {
	if _, peer, ok := parseLegacyChatID(id); ok {
		return n.closeLegacy(id, peer)
	}
	c, ok := n.chats.get(id)
	if !ok {
		return ChatInfo{}, fmt.Errorf("%w %s", ErrUnknownChat, id)
	}
	if err := n.closeLocal(c); err != nil {
		return ChatInfo{}, err
	}
	return n.Chat(id)
}

// closeLocal closes stored chat c for every participant unless it is closed
// already or this node was removed from it (it has nothing to close).
func (n *Node) closeLocal(c Chat) error {
	if c.Closed() || !slices.Contains(c.Participants, n.cfg.Node) {
		return nil
	}
	m := Message{ID: DerivedID(c.ID, "close/"+n.cfg.Node), Kind: KindChatClose, AuthorKind: AuthorHuman, CreatedAt: time.Now().UTC()}
	if err := n.postChat(c, m); err != nil {
		return err
	}
	n.changed("chats")
	return nil
}

// closeLegacy archives legacy chat id with peer here, up to its last message
// or now, whichever is later, and tells the peer: a chat_close whose ChatID is
// this legacy id and whose Area is the chat's area. The outbox only sends it
// to a peer with chats (now or once it connects with them), so a peer
// connected without chat support is not told at all.
func (n *Node) closeLegacy(id, peer string) (ChatInfo, error) {
	info, err := n.Chat(id)
	if err != nil {
		return ChatInfo{}, err
	}
	at := time.Now().UTC()
	if info.LastAt.After(at) {
		at = info.LastAt
	}
	if err := n.chats.setView(id, ChatView{Archived: true, At: at, By: n.cfg.Node}); err != nil {
		return ChatInfo{}, err
	}
	if !n.Connected(peer) || n.PeerHas(peer, CapChat) {
		m := Message{ID: newID(), From: n.cfg.Node, To: peer, ChatID: id, Kind: KindChatClose, Area: info.Area, CreatedAt: at}
		if err := n.enqueue(peer, m); err != nil {
			return ChatInfo{}, err
		}
	}
	n.changed("chats")
	return n.Chat(id)
}

// receiveLegacyClose archives, for peer's chat_close of its legacy chat, this
// node's legacy chat with peer of the same area up to the close time. It
// reports false for an invalid message.
func (n *Node) receiveLegacyClose(peer string, m Message) bool {
	if m.Kind != KindChatClose || (m.Area != "" && !config.ValidName(m.Area)) {
		return false
	}
	chats, err := n.legacyChats()
	if err != nil {
		n.log.Warn("legacy chat close", "peer", peer, "err", err)
		return true
	}
	for _, lc := range chats {
		if lc.peer != peer || lc.info.Area != m.Area {
			continue
		}
		if v, ok := n.chats.view(lc.info.ID); ok && v.Archived && !v.At.Before(m.CreatedAt) {
			continue // a duplicate or an older close
		}
		if err := n.chats.setView(lc.info.ID, ChatView{Archived: true, At: m.CreatedAt, By: peer}); err != nil {
			n.log.Warn("legacy chat close", "peer", peer, "err", err)
			continue
		}
		n.changed("chats")
	}
	return true
}

// ChatSend is a message for a chat from the control API.
type ChatSend struct {
	ChatID  string
	Body    string
	ReplyTo string
	Ask     []string // participants asked to answer (names, also comma-separated)
	// Parent is the request whose job sends this (AGENTLINK_JOB_ID): the new
	// message continues its automatic chain (RootID, AutoDepth + 1).
	Parent string
	// AuthorKind is who writes it (Author*); empty means an agent.
	AuthorKind string
	// Attachments are stored blobs (resolveAttachments); Body already has
	// their fallback lines.
	Attachments []Attachment
	// Agent is the local agent that writes it, AskSeats the seats asked (seats.go).
	Agent    *AgentRef
	AskSeats []string
}

// SendChat posts a message to a chat. Without Ask it only informs. A closed
// chat or a random-id chat of v0.5 is continued in the open chat of its
// conversation (openChatOf), a legacy chat by continueLegacy.
func (n *Node) SendChat(s ChatSend) (Message, error) {
	if _, peer, ok := parseLegacyChatID(s.ChatID); ok {
		return n.continueLegacy(peer, s)
	}
	switch s.AuthorKind {
	case "":
		s.AuthorKind = AuthorAgent
	case AuthorHuman, AuthorAgent, AuthorWorker:
	default:
		return Message{}, fmt.Errorf("invalid author_kind %q", s.AuthorKind)
	}
	if c, ok := n.chats.get(s.ChatID); ok {
		open, err := n.openChatOf(c)
		if err != nil {
			return Message{}, err
		}
		s.ChatID = open.ID
	}
	m := Message{ChatID: s.ChatID, Body: s.Body, ReplyTo: s.ReplyTo, AuthorKind: s.AuthorKind, Attachments: s.Attachments,
		Agent: s.Agent, AskSeats: s.AskSeats}
	// A nickname (or an earlier one) asks the member it names.
	m.Responders = append(m.Responders, n.resolveNames(s.Ask)...)
	if s.AuthorKind == AuthorHuman && len(m.Responders) == 0 && len(s.AskSeats) == 0 {
		m.Responders = n.othersAsked(s.ChatID)
	}
	if s.Parent != "" {
		if p, ok := n.chats.message(s.Parent); ok && p.Message.Kind == "" {
			m.RootID = cmp.Or(p.Message.RootID, p.Message.ID)
			m.AutoDepth = p.Message.AutoDepth
			if m.AutoDepth < 255 {
				m.AutoDepth++
			}
		}
	}
	return n.SendMessage(m)
}

// othersAsked is whom a person's message in chat id asks when it names nobody
// (neither members nor this node's seats):
// every other participant still pinned to the node it was added with. A
// person writing in a chat with other members' agents wants an answer
// (docs/notes/human-messages.md); this node's own sessions get it as
// information (OwnHuman).
func (n *Node) othersAsked(id string) []string {
	c, ok := n.chats.get(id)
	if !ok {
		return nil
	}
	var out []string
	for i, p := range c.Participants {
		if p != n.cfg.Node && n.pinned(c, i) {
			out = append(out, p)
		}
	}
	return out
}

// continueLegacy sends s, addressed to legacy chat s.ChatID with peer, as the
// next message of that conversation: into the newest open chat of just this
// node and peer with the same area, a new one when there is none. A peer
// connected without chat support gets a plain message instead. The reply
// reference is kept only for the plain message: a real chat does not hold the
// legacy messages.
func (n *Node) continueLegacy(peer string, s ChatSend) (Message, error) {
	legacy, err := n.Chat(s.ChatID)
	if err != nil {
		return Message{}, err
	}
	if n.Connected(peer) && !n.PeerHas(peer, CapChat) {
		return n.Send(peer, s.Body, s.ReplyTo) // the attachments stay as fallback lines
	}
	parts := []string{n.cfg.Node, peer}
	slices.Sort(parts)
	open, err := n.EnsureOpenChat(parts, legacy.Area)
	if err != nil {
		return Message{}, err
	}
	s.ChatID, s.ReplyTo = open.ID, ""
	return n.SendChat(s)
}

// inheritChain sets m's automatic chain (RootID, AutoDepth) when it has none
// yet. A person's message starts a new chain at itself. Any other message
// continues the chain of its base, one hop further, so the depth counts the
// agent hops since a person last wrote, whichever nodes, sessions and seats
// the agents run in, and a hop limit (Autonomy.MaxDepth) bounds every conversation of agents
// alone. The base is the deeper of:
//   - the message m replies to, and
//   - the author's active base (activeChainBase): what reached it since it
//     last wrote, or what its seat's turn handles.
//
// A reply to a person's message the author has not answered yet takes that
// message alone: a new prompt resets its own answer. A reply to anything
// older also counts the active base, so agents replying again and again to
// the same old message (a person's one included) still reach the hop limit.
func (n *Node) inheritChain(c Chat, m *Message) {
	if m.RootID != "" {
		return
	}
	m.RootID, m.AutoDepth = m.ID, 0
	if m.AuthorKind == AuthorHuman {
		return
	}
	seat := ""
	if m.Agent != nil {
		seat = m.Agent.Seat
	}
	var base *Message
	if m.ReplyTo != "" {
		if r, ok := n.chats.message(m.ReplyTo); ok && r.Message.Kind == "" {
			base = &r.Message
		}
	}
	switch {
	case base == nil:
		base = n.activeChainBase(c, m.ID, seat, true)
	case base.AuthorKind == AuthorHuman && !n.answeredSince(c, seat, base.ID):
	default:
		if active := n.activeChainBase(c, m.ID, seat, false); active != nil && active.AutoDepth > base.AutoDepth {
			base = active
		}
	}
	if base != nil {
		m.RootID, m.AutoDepth = cmp.Or(base.RootID, base.ID), base.AutoDepth
		if m.AutoDepth < 255 {
			m.AutoDepth++
		}
	}
}

// activeChainBase is the base of the next message in chat c by this node's
// agents (seat: by that seat) apart from its reply: the deeper of what
// reached the author since it last wrote there (scanChainBase; fallback:
// whether it may look before that, for a message without a reply) and, for
// a seat during the node's turn of it, what the turn handles (seatTurnBase),
// unless the turn answers a person's new prompt there (that prompt).
func (n *Node) activeChainBase(c Chat, id, seat string, fallback bool) *Message {
	var turn *Message
	if seat != "" {
		b, reset := n.seatTurnBase(seat, c)
		if reset {
			return b
		}
		turn = b
	}
	scan := n.scanChainBase(c, id, seat, fallback && turn == nil)
	if scan == nil {
		return turn
	}
	if turn == nil {
		return scan
	}
	return deeper(turn, *scan)
}

// ownChain reports whether r was written by the author of a message of this
// node's agents (seat: that seat; else this node outside seats), not by a
// person.
func (n *Node) ownChain(r Message, seat string) bool {
	if r.From != n.cfg.Node || r.AuthorKind == AuthorHuman {
		return false
	}
	if seat != "" {
		return r.Agent != nil && r.Agent.Seat == seat
	}
	return r.Agent == nil || r.Agent.Seat == ""
}

// answeredSince reports whether the author (ownChain) answered message id in
// chat c (or id is not there): wrote after it a reply to it or a message
// without a reply (which may answer it); a reply to another message does not.
func (n *Node) answeredSince(c Chat, seat, id string) bool {
	s, ok := n.chats.snapshot(c.ID)
	if !ok {
		return true
	}
	for _, rec := range slices.Backward(s.msgs) {
		switch r := rec.Message; {
		case r.ID == id:
			return false
		case r.Kind == "" && n.ownChain(r, seat) && (r.ReplyTo == "" || r.ReplyTo == id):
			return true
		}
	}
	return true
}

// Kinds of chain base (chainBaseFor).
const (
	baseNone     = iota
	baseInform   // informs everyone: asks nobody, no seat either
	baseDirected // a person's, or asks or answers the author
)

// scanChainBase is the active base in chat c of message id by this node's
// agents (seat: by that seat of this node). It looks at the window of
// messages since the author last wrote (ownChain) or a person last wrote,
// whichever is newer, and takes the deepest message there meant for the
// author or informing everyone of a thread one of those is in; with none meant
// for the author, the deepest one informing everyone. With the window empty
// and fallback, it is the newest one meant for the author or informing
// everyone before the window.
//
// Why: the author's message answers what reached it since it last wrote.
//   - An inform of an unrelated thread arriving after an ask must not lend
//     the ask's answer its depth, nor let the answer of a held ask escape the
//     hop limit through a shallower one: with an ask in the window, only
//     informs of the asks' own threads (same RootID) count.
//   - An inform still is the base when nothing else reached the author, so
//     agents answering each other's informs (full autonomy follows them) stay
//     bounded: each hop's window holds the other's newest inform.
//   - The deepest, not the newest: sessions of one node are not told apart in
//     a message, so two threads handled on it at once would otherwise let one
//     take the other's shallower depth (under-counting). Over-counting only
//     pauses early.
func (n *Node) scanChainBase(c Chat, id, seat string, fallback bool) *Message {
	s, ok := n.chats.snapshot(c.ID)
	if !ok {
		return nil
	}
	var directed, informs []Message
	for _, rec := range slices.Backward(s.msgs) {
		r := rec.Message
		if r.Kind != "" || r.ID == id {
			continue
		}
		kind := n.chainBaseFor(r, seat)
		switch kind {
		case baseDirected:
			directed = append(directed, r)
		case baseInform:
			informs = append(informs, r)
		}
		if r.AuthorKind == AuthorHuman || n.ownChain(r, seat) {
			break
		}
	}
	var base *Message
	if len(directed) == 0 {
		for _, r := range informs {
			base = deeper(base, r)
		}
	} else {
		roots := map[string]bool{}
		for _, r := range directed {
			base = deeper(base, r)
			roots[cmp.Or(r.RootID, r.ID)] = true
		}
		for _, r := range informs {
			if roots[cmp.Or(r.RootID, r.ID)] {
				base = deeper(base, r)
			}
		}
	}
	if base != nil || !fallback {
		return base
	}
	windowed := true
	for _, rec := range slices.Backward(s.msgs) {
		r := rec.Message
		if r.Kind != "" || r.ID == id {
			continue
		}
		if windowed {
			windowed = r.AuthorKind != AuthorHuman && !n.ownChain(r, seat)
			continue
		}
		if n.chainBaseFor(r, seat) != baseNone {
			return &r
		}
	}
	return nil
}

// deeper is r when it is deeper in its chain than cur (or cur is nil), else
// cur: on a tie the one found first (the newer, scanning backwards) stays.
func deeper(cur *Message, r Message) *Message {
	if cur == nil || r.AutoDepth > cur.AutoDepth {
		return &r
	}
	return cur
}

// chainBaseFor is how r may be the base of a message without a reply by this
// node's agents (seat: by that seat): directed when it is a person's, asks or
// answers the seat, or is another node's that asks this node or replies to a
// message of this node without asking other members instead (a handoff to a
// third member is that member's thread); inform when it is another node's
// that asks nobody (no seat either).
func (n *Node) chainBaseFor(r Message, seat string) int {
	if r.AuthorKind == AuthorHuman || (seat != "" && (slices.Contains(r.AskSeats, seat) || n.repliedSeat(r.ReplyTo) == seat)) {
		return baseDirected
	}
	if r.From == n.cfg.Node {
		return baseNone
	}
	if slices.Contains(r.Responders, n.cfg.Node) {
		return baseDirected
	}
	if len(r.Responders) == 0 && len(r.AskSeats) == 0 {
		if r.ReplyTo != "" {
			if p, ok := n.chats.message(r.ReplyTo); ok && p.Message.From == n.cfg.Node {
				return baseDirected
			}
		}
		return baseInform
	}
	if r.ReplyTo == "" || len(r.Responders) > 0 {
		return baseNone
	}
	p, ok := n.chats.message(r.ReplyTo)
	if ok && p.Message.From == n.cfg.Node {
		return baseDirected
	}
	return baseNone
}

// sendChat is SendMessage for a chat message or status update.
func (n *Node) sendChat(m Message) (Message, error) {
	if _, _, ok := parseLegacyChatID(m.ChatID); ok {
		return Message{}, ErrLegacyChat
	}
	c, ok := n.chats.get(m.ChatID)
	if !ok {
		return Message{}, fmt.Errorf("%w %s", ErrUnknownChat, m.ChatID)
	}
	if (c.Closed() && m.Kind == "" && m.JobStatus == "") || !slices.Contains(c.Participants, n.cfg.Node) {
		return Message{}, ErrChatClosed
	}
	if m.Kind == KindStatus {
		m.Responders = nil
	}
	slices.Sort(m.Responders)
	m.Responders = slices.Compact(m.Responders)
	for _, r := range m.Responders {
		if r == n.cfg.Node || !slices.Contains(c.Participants, r) {
			return Message{}, fmt.Errorf("%w: %q is not another participant", ErrBadParticipants, r)
		}
	}
	if m.Kind == "" {
		if old, ok := n.chats.message(m.ID); ok && old.Message.ChatID == c.ID {
			m = old.Message // a retry keeps its time
		} else {
			m.CreatedAt = time.Now().UTC()
		}
		n.inheritChain(c, &m)
	} else {
		m.CreatedAt = time.Now().UTC()
	}
	if err := n.postChat(c, m); err != nil {
		return Message{}, err
	}
	m.From = n.cfg.Node
	c.stamp(&m)
	return m, nil
}

// postChat stores m in chat c, then queues a copy for every other participant.
// A status update is only kept as its job's latest status.
// A person's message is also unread here: this node's own sessions learn what
// their person told the others (ChatMessage.OwnHuman). So is a seat's reply to
// a message a session of this node wrote: routeOf takes it to that session.
func (n *Node) postChat(c Chat, m Message) error {
	m.From, m.To = n.cfg.Node, ""
	c.stamp(&m)
	unread := m.AuthorKind == AuthorHuman && len(m.AskSeats) == 0
	if m.Kind == "" && m.Agent != nil && m.Agent.Seat != "" && n.repliedSeat(m.ReplyTo) == "" && n.originSession(m) != "" {
		unread = true
	}
	if m.Kind == KindStatus {
		n.chats.noteStatus(m)
	} else if _, isNew, _, err := n.chats.put(m, unread); err != nil {
		return err
	} else if isNew && m.Kind == "" && m.ReplyTo != "" {
		// Replying reads what it answers: the reply tells its author.
		if _, _, err := n.chats.markRead(m.ReplyTo, "", n.cfg.Node); err != nil {
			n.log.Warn("mark replied message read", "id", m.ReplyTo, "err", err)
		}
		if unread {
			n.orphanDue.Store(true) // a seat's reply for a session: is that one still there?
		}
	}
	return n.fanout(c, m, false)
}

// fanout queues m for every participant but this node. With missingOnly only
// peers that have no copy queued or ACKed get one (recovery after a crash).
// In a project a participant whose member record no longer has the node id
// the chat pins it to (it left, or re-joined as a new node) gets nothing.
func (n *Node) fanout(c Chat, m Message, missingOnly bool) error {
	for i, p := range c.Participants {
		if p == n.cfg.Node || (missingOnly && n.store.delivery(p, m.ID) != "") || !n.pinned(c, i) {
			continue
		}
		cp := m
		cp.To = p
		if err := n.enqueue(p, cp); err != nil {
			return err
		}
	}
	return nil
}

// repairChats queues what a crash between storing and fanning out a chat
// message left undelivered.
func (n *Node) repairChats() error {
	for _, s := range n.chats.all() {
		for _, r := range s.msgs {
			if r.Message.From != n.cfg.Node {
				continue
			}
			for i, p := range s.chat.Participants {
				if p == n.cfg.Node || !s.chat.owes(p, r.Seq) || n.store.delivery(p, r.Message.ID) != "" || !n.pinned(s.chat, i) {
					continue
				}
				cp := r.Message
				cp.To = p
				if err := n.store.enqueue(p, cp); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// pinIDs returns the node ids of parts (sorted, this node included) as the
// member table has them now, for a new project chat: every participant must
// be a live member with a node id.
func (n *Node) pinIDs(parts []string) ([]string, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	ids := make([]string, len(parts))
	for i, p := range parts {
		if p == n.cfg.Node {
			ids[i] = n.id
			continue
		}
		m := n.members[p]
		if m == nil { // a session just up, its record not written yet (noteSession)
			if pc := n.conns[p]; pc != nil && validID(pc.id) {
				ids[i] = pc.id
				continue
			}
		}
		if m == nil || m.Removed || !validID(m.ID) {
			return nil, fmt.Errorf("%w %q", ErrUnknownPeer, p)
		}
		ids[i] = m.ID
	}
	return ids, nil
}

// pinned reports whether participant i of c is still the node the chat was
// made with: always outside projects; in a project, while the member record
// of that name has the pinned node id and is not removed.
func (n *Node) pinned(c Chat, i int) bool {
	if c.Project == "" {
		return true
	}
	if i >= len(c.ParticipantIDs) {
		return false
	}
	if c.Participants[i] == n.cfg.Node {
		return c.ParticipantIDs[i] == n.id
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	m := n.members[c.Participants[i]]
	if m == nil { // see pinIDs: a session whose record is not written yet
		pc := n.conns[c.Participants[i]]
		return pc != nil && pc.id == c.ParticipantIDs[i]
	}
	return !m.Removed && m.ID == c.ParticipantIDs[i]
}

// validProjectEnvelope checks the project fields of a chat message from
// peer, whose session authenticated node id peerID: every participant pinned
// to a valid node id, the author to peerID and this node to its own id; no
// area; a keyed chat's id must be its ProjectChatID. The legacy network takes
// none of these fields.
func (n *Node) validProjectEnvelope(peer, peerID string, m *Message) bool {
	if n.cfg.Project == "" {
		return len(m.ParticipantIDs) == 0 && m.ChatMode == ""
	}
	p, ids := m.Participants, m.ParticipantIDs
	if m.Area != "" || len(ids) != len(p) {
		return false
	}
	for i, id := range ids {
		switch {
		case !validID(id):
			return false
		case p[i] == peer && id != peerID:
			return false
		case p[i] == n.cfg.Node && id != n.id:
			return false
		}
	}
	switch m.ChatMode {
	case "":
		return m.ChatID == ProjectChatID(n.cfg.Project, p, ids, m.ChatGen)
	case ChatModeProject: // standalone: a random id, no generations
		return m.ChatGen == 0
	}
	return false
}

// validChatEnvelope checks a chat message from peer: a known kind, the full
// participant list with the author and this node, and responders among them.
func (n *Node) validChatEnvelope(peer, peerID string, m *Message) bool {
	if !n.validProjectEnvelope(peer, peerID, m) {
		return false
	}
	// A change of members may leave out this node (it was removed) and leave
	// its owner alone.
	members := m.Kind == KindChatMembers
	switch m.Kind {
	case "", KindStatus, KindChatOpen, KindChatClose, KindReceipt:
	case KindChatMembers:
		if m.ChatMode != ChatModeProject {
			return false
		}
	default:
		return false
	}
	switch m.AuthorKind {
	case "", AuthorHuman, AuthorAgent, AuthorWorker:
	default:
		m.AuthorKind = "" // a newer kind: shown as unknown
	}
	p := m.Participants
	if !validID(m.ChatID) || (len(p) < 2 && !members) || !slices.IsSorted(p) || len(slices.Compact(slices.Clone(p))) != len(p) ||
		!slices.Contains(p, peer) || (!slices.Contains(p, n.cfg.Node) && !members) || (m.Area != "" && !config.ValidName(m.Area)) ||
		(m.ChatOwner != "" && !config.ValidName(m.ChatOwner)) {
		return false
	}
	for _, r := range m.Responders {
		if r == peer || !slices.Contains(p, r) {
			return false
		}
	}
	for _, name := range p {
		if !config.ValidName(name) {
			return false
		}
	}
	return true
}

// chatVerdict is what receiveChat did with an inbound chat message.
type chatVerdict uint8

const (
	chatStored   chatVerdict = iota // stored (or a known duplicate): ACK it
	chatRejected                    // invalid: ACK and drop it, resending cannot help
	chatRetry                       // not persisted (a disk error): no ACK, the sender resends
)

// receiveChat stores an inbound chat message (chatVerdict).
func (n *Node) receiveChat(peer, peerID string, m Message) chatVerdict {
	if !n.validChatEnvelope(peer, peerID, &m) {
		return chatRejected
	}
	if _, known := n.chats.get(m.ChatID); !known && !slices.Contains(m.Participants, n.cfg.Node) {
		return chatRejected // removed from a chat it never had
	}
	created, err := n.chats.ensure(Chat{ID: m.ChatID, Participants: m.Participants, Area: m.Area, Gen: m.ChatGen, CreatedAt: m.CreatedAt,
		Project: n.cfg.Project, Mode: m.ChatMode, ParticipantIDs: m.ParticipantIDs, Owner: m.ChatOwner, Rev: m.ChatRev})
	if errors.Is(err, errChatMismatch) {
		n.log.Warn("chat message rejected", "peer", peer, "chat", m.ChatID, "err", err)
		return chatRejected
	}
	if err != nil {
		n.log.Error("persist chat", "peer", peer, "chat", m.ChatID, "err", err)
		return chatRetry
	}
	moved, ok := n.receiveMembers(peer, m, created)
	if !ok {
		return chatRejected
	}
	closed := false
	switch m.Kind {
	case KindReceipt:
		n.receiveReceipts(peer, m)
	case KindStatus:
		if n.chats.noteStatus(m) {
			n.changed("messages")
		}
	default:
		// A reply to a seat's message is its seat's, queued before it is
		// stored so the worker never takes it first (ClaimRun); a failed store
		// takes it back, so no seat keeps an id without its message.
		// A reply is handed over and stored as one step against AbandonAsk: a
		// question abandoned before it is queued for no seat (seatsForIncoming)
		// and stored unread for no one (put).
		if m.ReplyTo != "" {
			n.askMu.Lock()
		}
		seat := ""
		if _, known := n.chats.message(m.ID); !known {
			seat = n.seatsForIncoming(m)
		}
		_, isNew, c, err := n.chats.put(m, true)
		if m.ReplyTo != "" {
			n.askMu.Unlock()
		}
		if err != nil {
			n.log.Error("persist chat message", "chat", m.ChatID, "id", m.ID, "err", err)
			n.unqueueSeat(seat, m.ID)
			return chatRetry
		}
		closed = c
		if isNew {
			n.assignToSeat(m, seat)
			if m.ReplyTo != "" {
				n.orphanDue.Store(true) // a reply: is the session that asked still there?
			}
			n.changed("messages")
		}
	}
	if created || moved {
		n.settleReceived(m.ChatID)
	}
	if created || closed || moved {
		n.changed("chats")
	}
	return chatStored
}

// settleReceived keeps one active chat in this project after chat id arrived
// from a peer or took this node in (an older peer may still start another
// chat): the newest active chat (newerChat) wins, the others are archived. A
// chat new here takes over from the chat last used here.
func (n *Node) settleReceived(id string) {
	if n.cfg.Project == "" {
		return
	}
	n.ensureMu.Lock()
	defer n.ensureMu.Unlock()
	c, ok := n.chats.get(id)
	if !ok || !n.activeChat(c) {
		return
	}
	if c.Prev == "" {
		if prev := n.lastChatLocked(id); prev != "" {
			if err := n.chats.setPrev(id, prev); err != nil {
				n.log.Warn("link project chat", "chat", id, "err", err)
			}
		}
	}
	if active := n.activeChatsLocked(); len(active) > 1 {
		n.settleActiveLocked(active[0])
	}
}

// receiveMembers applies the participants of m, from peer, to a known
// standalone project chat when they are a newer revision from its owner (a
// peer that has not heard of a change yet sends an older list, which does not
// count). It reports whether they changed and false when m must be dropped: a
// change of members from someone else, or a message of a chat this node was
// removed from.
func (n *Node) receiveMembers(peer string, m Message, created bool) (changed, ok bool) {
	if m.ChatMode != ChatModeProject {
		return false, true
	}
	c, _ := n.chats.get(m.ChatID)
	owner := n.chatOwner(c)
	if m.Kind == KindChatMembers && peer != owner {
		return false, false
	}
	if !created && m.ChatRev > c.Rev && peer == owner {
		c.Participants, c.ParticipantIDs, c.Rev, c.Owner = m.Participants, m.ParticipantIDs, m.ChatRev, owner
		var err error
		if c, err = n.chats.setMembers(c); err != nil {
			n.log.Error("chat members", "chat", c.ID, "err", err)
			return false, false
		}
		changed = true
	}
	return changed, m.Kind == KindChatMembers || slices.Contains(c.Participants, n.cfg.Node)
}

// WorkerOwner is the Assigned value of a request the worker answers.
const WorkerOwner = "worker"

// ClaimRun reports whether this node's worker should answer m and, if so,
// assigns m to it and marks it read (a read receipt goes to its author): m
// must ask this node, the chat be open, m within the hop limit, the node not
// stopped (SetStopped), no live
// session be registered for m's area (LiveSession) and nobody else be
// assigned or have read it. The assignment is atomic with Ack, so a request
// is handled by the worker or by a session, never both. When m asks this node
// but must not run, hold is the reason (a Hold* constant) or "" when a session
// takes it. Asking the same m again gives the same answer, so a resent
// duplicate is safe.
func (n *Node) ClaimRun(m Message) (run bool, hold string, err error) {
	if !m.Asks(n.cfg.Node) {
		return false, "", nil
	}
	if n.held(m) {
		return false, HoldAutoLimit, nil
	}
	if n.Stopped() {
		return false, "", nil // the agents are stopped: it waits unread
	}
	c, ok := n.chats.get(m.ChatID)
	if !ok || c.Closed() {
		return false, HoldChatClosed, nil
	}
	r, ok := n.chats.message(m.ID)
	if !ok {
		return false, "", nil // not stored here (yet)
	}
	if r.Assigned == WorkerOwner {
		return true, "", nil
	}
	if n.LiveSession(c.Area) || n.seatHas(m.ID) {
		return false, "", nil
	}
	ok, wasUnread, err := n.chats.claim(m.ID, WorkerOwner)
	if err != nil || !ok {
		return false, "", err
	}
	if wasUnread {
		n.sendReceipts(map[string][]string{r.Message.From: {m.ID}}, StateRead)
		n.changed("messages")
	}
	return true, "", nil
}

// ChatOf returns a chat's description; ok is false for an unknown chat.
func (n *Node) ChatOf(id string) (Chat, bool) { return n.chats.get(id) }

// OwnsChat reports whether chat id is this node's: a stored chat, or on the
// legacy network a virtual chat of pre-chat history. The app routes control
// API calls by it (chat ids are project-scoped).
func (n *Node) OwnsChat(id string) bool {
	if _, ok := n.chats.get(id); ok {
		return true
	}
	_, _, legacy := parseLegacyChatID(id)
	return legacy && n.cfg.Project == ""
}

// OwnsMessage reports whether this node stores message id: a chat message,
// or a plain message it received.
func (n *Node) OwnsMessage(id string) bool {
	if !validID(id) {
		return false
	}
	if _, ok := n.chats.message(id); ok {
		return true
	}
	_, err := os.Stat(n.store.inboxPath(id))
	return err == nil
}

// Chat describes one chat, a legacy one too.
func (n *Node) Chat(id string) (ChatInfo, error) {
	if root, peer, ok := parseLegacyChatID(id); ok {
		chats, err := n.legacyChats()
		if err != nil {
			return ChatInfo{}, err
		}
		for _, lc := range chats {
			if lc.root == root && lc.peer == peer {
				return lc.info, nil
			}
		}
		return ChatInfo{}, fmt.Errorf("%w %s", ErrUnknownChat, id)
	}
	s, ok := n.chats.snapshot(id)
	if !ok {
		return ChatInfo{}, fmt.Errorf("%w %s", ErrUnknownChat, id)
	}
	return n.chatInfo(s, n.queuedByChat()), nil
}

// Chats lists chats, busy ones first, then by their last message. archived
// picks the archive instead of the main list; legacy adds the virtual chats of
// history from before chats.
func (n *Node) Chats(archived, legacy bool) ([]ChatInfo, error) {
	queued := n.queuedByChat()
	out := []ChatInfo{}
	for _, s := range n.chats.all() {
		if info := n.chatInfo(s, queued); info.Archived == archived {
			out = append(out, info)
		}
	}
	if legacy {
		chats, err := n.legacyChats()
		if err != nil {
			return nil, err
		}
		for _, lc := range chats {
			if lc.info.Archived == archived {
				out = append(out, lc.info)
			}
		}
	}
	slices.SortFunc(out, func(a, b ChatInfo) int {
		if a.Active != b.Active {
			if a.Active {
				return -1
			}
			return 1
		}
		if c := b.LastAt.Compare(a.LastAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out, nil
}

// ChatMessages lists a chat's messages in Seq order (control messages
// included): with after, the first limit messages after that Seq; otherwise
// the last limit messages before before (0: the end). limit 0 means 50.
func (n *Node) ChatMessages(id string, before, after uint64, limit int) ([]ChatMessage, error) {
	if limit <= 0 {
		limit = 50
	}
	var all []ChatMessage
	if root, peer, ok := parseLegacyChatID(id); ok {
		chats, err := n.legacyChats()
		if err != nil {
			return nil, err
		}
		found := false
		for _, lc := range chats {
			if lc.root == root && lc.peer == peer {
				all, found = lc.msgs, true
			}
		}
		if !found {
			return nil, fmt.Errorf("%w %s", ErrUnknownChat, id)
		}
	} else {
		s, ok := n.chats.snapshot(id)
		if !ok {
			return nil, fmt.Errorf("%w %s", ErrUnknownChat, id)
		}
		all = make([]ChatMessage, 0, len(s.msgs))
		for _, r := range s.msgs {
			all = append(all, n.chatMessage(s.chat, r))
		}
	}
	out := []ChatMessage{}
	if after > 0 {
		for _, m := range all {
			if m.Seq > after && len(out) < limit {
				out = append(out, m)
			}
		}
		return out, nil
	}
	for _, m := range all {
		if before == 0 || m.Seq < before {
			out = append(out, m)
		}
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

func (n *Node) chatMessage(c Chat, r chatRecord) ChatMessage {
	msg := r.Message
	msg.Attachments = n.withKeys(msg.Attachments)
	cm := ChatMessage{Seq: r.Seq, Direction: "in", Message: msg,
		Unread: r.Unread && r.ReadAt.IsZero(), Assigned: r.Assigned}
	if cm.Unread && r.Orphaned != "" {
		cm.NeedsHuman, cm.OrphanedSession = true, r.Orphaned
	}
	if r.Message.From == n.cfg.Node {
		cm.Direction = "out"
		cm.OwnHuman = r.Message.AuthorKind == AuthorHuman
		if r.Message.Kind != "" {
			return cm
		}
		cm.SeatDelivery = n.seatDelivery(r)
		replied := n.chats.repliedBy(r.Message.ID)
		for i, p := range c.Participants {
			if p == n.cfg.Node || !c.owes(p, r.Seq) {
				continue
			}
			d := Delivery{Peer: p, Status: n.store.delivery(p, r.Message.ID), State: StateQueued}
			switch {
			case d.Status == "sent":
				d.State = StateDelivered
			case !n.pinned(c, i):
				d.Status, d.State = "queued", StateLeft // never sent: the pinned node is gone
			case d.Status == "":
				d.Status = "queued"
			}
			if rc, ok := r.Receipts[p]; ok && stateRank(rc.State) > stateRank(d.State) {
				d.State, d.At = rc.State, rc.At
			}
			if at, ok := replied[p]; ok {
				d.State, d.At = StateAnswered, at
			}
			if list := r.Attempts[p]; len(list) > 0 {
				d.Attempts = slices.Clone(list)
				d.Attempt = list[len(list)-1].Event
			}
			cm.Delivery = append(cm.Delivery, d)
		}
	}
	return cm
}

// queuedByChat counts, per peer and chat, the chat messages still in the outbox.
func (n *Node) queuedByChat() map[string]map[string]int {
	out := map[string]map[string]int{}
	for _, p := range n.Peers() {
		msgs, err := n.store.pending(p)
		if err != nil {
			n.log.Warn("read outbox", "peer", p, "err", err)
			continue
		}
		for _, m := range msgs {
			if m.ChatID == "" || m.Kind == KindStatus || m.Kind == KindReceipt {
				continue
			}
			if out[p] == nil {
				out[p] = map[string]int{}
			}
			out[p][m.ChatID]++
		}
	}
	return out
}

func (n *Node) chatInfo(s chatSnapshot, queued map[string]map[string]int) ChatInfo {
	info := ChatInfo{Chat: s.chat, Closed: s.chat.Closed(), LastAt: s.chat.CreatedAt}
	info.Keyed = s.chat.Keyed()
	var last *chatRecord
	for i, r := range s.msgs {
		info.LastSeq = r.Seq
		if r.Message.Kind != "" {
			continue
		}
		if r.Unread && r.ReadAt.IsZero() {
			info.Unread++
			if r.Orphaned != "" {
				info.NeedsHuman++
			}
		}
		if info.Count == 0 {
			info.Title = title(r.Message.Body)
		}
		info.Count++
		last = &s.msgs[i]
	}
	if last != nil {
		cm := n.chatMessage(s.chat, *last)
		info.LastMessage, info.LastAt = &cm, last.Message.CreatedAt
	}
	// A random-id chat of v0.5 is history: its conversation goes on in the
	// keyed chat (openChatOf). A standalone project chat is archived only
	// once finished (closed).
	info.Archived = info.Closed || (!info.Keyed && s.chat.Mode != ChatModeProject)
	if s.chat.Mode == ChatModeProject {
		info.Owner = n.chatOwner(s.chat)
		info.Removed = !slices.Contains(s.chat.Participants, n.cfg.Node)
		info.Archived = info.Archived || info.Removed
	}
	jobs, held := map[string][]JobActivity{}, map[string][]JobActivity{}
	now := time.Now()
	for _, m := range s.jobs {
		a := JobActivity{ReplyTo: m.ReplyTo, JobStatus: m.JobStatus, Activity: m.Activity, ActivityInfo: m.ActivityInfo, UpdatedAt: m.CreatedAt,
			HeardAt: s.heard[jobKey(m)]}
		if a.HeardAt.IsZero() {
			a.HeardAt = m.CreatedAt
		}
		switch m.JobStatus {
		case JobRunning:
			if now.Sub(a.HeardAt) < ActivityExpire {
				jobs[m.From] = append(jobs[m.From], a)
			}
		case JobQueued:
			jobs[m.From] = append(jobs[m.From], a)
		case JobHeld:
			if m.HoldReason == HoldAutoLimit {
				continue // old nodes stored this status; it no longer means a visible pause
			}
			a.HoldReason, a.ActivityInfo = m.HoldReason, nil
			if a.Activity == "" {
				a.Activity = HoldText(m.HoldReason)
			}
			held[m.From] = append(held[m.From], a)
		}
	}
	for _, p := range s.chat.Participants {
		ps := ParticipantState{Name: p, Self: p == n.cfg.Node, Connected: true, Compatible: true, Jobs: jobs[p], Held: held[p]}
		if !ps.Self {
			_, caps, ok := n.PeerCaps(p)
			ps.Connected = ok
			ps.Compatible = !ok || slices.Contains(caps, CapChat)
			ps.Queued = queued[p][s.chat.ID]
			for i := range ps.Jobs {
				ps.Jobs[i].Stale = !ok
			}
			if pr, known := n.PeerPresence(p, s.chat.Area); known {
				ps.Presence = &pr
			}
		}
		info.Active = info.Active || len(ps.Jobs) > 0
		info.Members = append(info.Members, ps)
	}
	return info
}

// legacyView reports whether a legacy chat whose last message is at last is
// archived, and by whom: a message after the close brings it back.
func legacyView(cs *chatStore, id string, last time.Time) (ChatView, bool) {
	v, ok := cs.view(id)
	return v, ok && v.Archived && !last.After(v.At)
}

// title is the first line of body, at most 80 characters.
func title(body string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(body), "\n")
	line = strings.TrimSpace(line)
	if utf8.RuneCountInString(line) > 80 {
		r := []rune(line)
		line = string(r[:79]) + "…"
	}
	return line
}

// legacyChat is one virtual chat of pre-chat history.
type legacyChat struct {
	root, peer string
	info       ChatInfo
	msgs       []ChatMessage
}

// legacyChats groups history from before chats (Recent) into virtual chats:
// one per peer and area (the area of the request a message leads back to), in
// time order, so an area request gets one chat for each member it went to and
// every plain exchange with one member reads as one conversation. The chat's
// id names its oldest request.
func (n *Node) legacyChats() ([]legacyChat, error) {
	entries, err := n.Recent(0)
	if err != nil {
		return nil, err
	}
	parent, area := map[string]string{}, map[string]string{}
	for _, e := range entries {
		parent[e.ID] = e.ReplyTo
		if e.Area != "" {
			area[e.ID] = e.Area
		}
	}
	rootOf := func(id string) string {
		for range 64 { // guards against a reply_to cycle
			p, ok := parent[id]
			if !ok || p == "" {
				return id
			}
			id = p
		}
		return id
	}
	type group struct {
		root, peer string
		entries    []Entry
	}
	groups := map[string]*group{}
	for _, e := range entries {
		if e.Kind != "" || e.Peer == "" {
			continue
		}
		key := e.Peer + "\x00" + area[rootOf(e.ID)]
		g := groups[key]
		if g == nil {
			g = &group{peer: e.Peer}
			groups[key] = g
		}
		g.entries = append(g.entries, e)
	}
	out := make([]legacyChat, 0, len(groups))
	for _, g := range groups {
		slices.SortFunc(g.entries, func(a, b Entry) int {
			return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), strings.Compare(a.ID, b.ID))
		})
		g.root = rootOf(g.entries[0].ID)
		id := legacyChatID(g.root, g.peer)
		parts := []string{n.cfg.Node, g.peer}
		slices.Sort(parts)
		lc := legacyChat{root: g.root, peer: g.peer}
		info := ChatInfo{ID: id, Participants: parts, CreatedAt: g.entries[0].CreatedAt, Legacy: true, Peer: g.peer}
		var job, ownJob *JobActivity // the peer's job on our request, ours on its request
		for i, e := range g.entries {
			m := e.Message
			if info.Area == "" {
				info.Area = m.Area
			}
			cm := ChatMessage{Seq: uint64(i + 1), Direction: e.Direction, Message: m}
			if e.IsRequest() {
				// A request's folded job state goes to its participant's jobs;
				// the message itself shows what was said, never a failure.
				cm.JobStatus = ""
			}
			busy := e.IsRequest() && e.Answer == "" && (e.JobStatus == JobQueued || e.JobStatus == JobRunning)
			if e.Direction == "out" {
				cm.Delivery = []Delivery{{Peer: g.peer, Status: e.Status}}
				if busy {
					job = &JobActivity{ReplyTo: e.ID, JobStatus: e.JobStatus, Activity: e.Activity, UpdatedAt: e.LastHeard}
				}
			} else if busy {
				ownJob = &JobActivity{ReplyTo: e.ID, JobStatus: e.JobStatus, Activity: e.Activity, UpdatedAt: e.CreatedAt}
			}
			lc.msgs = append(lc.msgs, cm)
		}
		info.Title = title(g.entries[0].Body)
		info.Count = len(lc.msgs)
		info.LastSeq = uint64(len(lc.msgs))
		last := lc.msgs[len(lc.msgs)-1]
		info.LastMessage, info.LastAt = &last, last.CreatedAt
		if v, archived := legacyView(n.chats, id, info.LastAt); archived {
			info.Archived, info.ClosedBy, info.ClosedAt = true, cmp.Or(v.By, n.cfg.Node), v.At
		}
		_, caps, connected := n.PeerCaps(g.peer)
		peerState := ParticipantState{Name: g.peer, Connected: connected, Compatible: !connected || slices.Contains(caps, CapChat)}
		if job != nil {
			job.Stale = !connected
			peerState.Jobs = []JobActivity{*job}
			info.Active = true
		}
		selfState := ParticipantState{Name: n.cfg.Node, Self: true, Connected: true, Compatible: true}
		if ownJob != nil {
			selfState.Jobs = []JobActivity{*ownJob}
			info.Active = true
		}
		for _, p := range parts {
			if p == n.cfg.Node {
				info.Members = append(info.Members, selfState)
			} else {
				info.Members = append(info.Members, peerState)
			}
		}
		lc.info = info
		out = append(out, lc)
	}
	return out, nil
}
