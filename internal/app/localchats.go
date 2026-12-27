package app

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/UberMorgott/agent-link/internal/config"
	"github.com/UberMorgott/agent-link/internal/gitwt"
	"github.com/UberMorgott/agent-link/internal/node"
	"github.com/UberMorgott/agent-link/internal/settings"
)

// Local agent chats of discuss (settings.LocalChat). An agent session asks in
// its own chat by default (owned: settings.LocalChat.Owner), one per
// (project, owner, topic), so its thread with the asked agent continues and
// no other session shares it; a person, or an agent passing shared, asks in
// the folder's project chat or a topic's persistent chat of the project. A
// caller may also start a temporary chat. Each such chat is a local binding of
// its own: one chat, its own seats, never on the network and never picked by
// folder routing.

// Chat scopes (LocalChatView.Scope).
const (
	ChatScopeProject             = "project"
	ChatScopeProjectTemporary    = "project_temporary"
	ChatScopeFolderless          = "folderless"
	ChatScopeFolderlessTemporary = "folderless_temporary"
)

const (
	// TempChatIdle is how long a temporary chat stays after its last activity
	// once none of its sessions is live and nothing in it is pending.
	TempChatIdle = 24 * time.Hour
	// StaleUnreadTTL is how long an unread reply (or a seat's failed pending
	// messages on a removed folder) keeps a retired, expired temporary,
	// finished, or folder_missing local binding before GC collects it.
	StaleUnreadTTL = 7 * 24 * time.Hour
	// LocalIdleTTL is how long any local chat, and a folder's local project
	// without chats, stays after its last use (unused).
	LocalIdleTTL = 7 * 24 * time.Hour
	// EmptyChatGrace is how long a temporary chat with no seat and no message
	// stays after its last use, even while its owner lives: nothing in it
	// is worth keeping.
	EmptyChatGrace = 2 * time.Minute
	// ChatLiveGrace is how long a local chat stays shown after it stopped
	// being live (LocalChatView.LiveEndedAt); the project list is told again
	// when it lapses.
	ChatLiveGrace = 60 * time.Second
)

var errUnknownLocalChat = errors.New("unknown local chat")

// LocalChatView is a local chat as the API shows it (ProjectView, discuss).
type LocalChatView struct {
	Scope   string `json:"scope"`
	Topic   string `json:"topic,omitempty"`
	Project string `json:"project,omitempty"` // the folder's local project; "" outside projects
	Folder  string `json:"folder,omitempty"`  // where its agents work
	// ExpiresAt is the earliest time the chat is removed as idle (localChatTTL):
	// a temporary one stays longer while one of its sessions is live or
	// something is pending, at most LocalIdleTTL unless something runs.
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	// Owner is the agent the chat belongs to (settings.LocalChat.Owner);
	// absent for a shared chat.
	Owner *settings.LocalChatOwner `json:"owner,omitempty"`

	// The state below is set in the project list (localChatViewLocked), not in
	// a discuss answer.

	// Live: the chat is in use (localChatLiveLocked); a retired one never is.
	Live bool `json:"live"`
	// LiveEndedAt is when it stopped being live (absent while live): the page
	// keeps it shown for ChatLiveGrace from then.
	LiveEndedAt time.Time `json:"live_ended_at,omitzero"`
	// Retired: its owner ended and only an unread reply holds it (retire.go);
	// hidden from the sidebar, its reply shows as needs_human.
	Retired bool `json:"retired,omitempty"`
	// Waiting: a discuss caller waits for a reply, or an asked agent's turn
	// runs or is queued (SeatView.TurnQueued).
	Waiting bool `json:"waiting,omitempty"`
	// LastActive is the chat's last message or use.
	LastActive time.Time `json:"last_active,omitzero"`
}

// LocalActivityView is whether a folder's local project chat is in use
// (localChatLiveLocked: a caller waits, a turn or job runs) and its last
// message or use (ProjectView.Activity).
type LocalActivityView struct {
	Live        bool      `json:"live"`
	LiveEndedAt time.Time `json:"live_ended_at,omitzero"` // as in LocalChatView
	Waiting     bool      `json:"waiting,omitempty"`
	LastActive  time.Time `json:"last_active,omitzero"`
}

// localChatViewLocked is the view of the local chat of binding b with its
// live state now; nil for a folder's project binding.
func (a *App) localChatViewLocked(b settings.ProjectBinding) *LocalChatView {
	if b.Chat == nil {
		return nil
	}
	v := localChatViewOf(b.Chat)
	st := a.localChatLiveLocked(b)
	v.Live, v.LiveEndedAt, v.Waiting, v.LastActive = st.live, st.endedAt, st.waiting, st.last
	if ttl := localChatTTL(b.Chat); ttl == TempChatIdle {
		v.ExpiresAt = st.last.Add(ttl)
	} else if !st.used.IsZero() {
		v.ExpiresAt = st.used.Add(ttl)
	}
	return &v
}

// localChatTTL is how long local chat lc stays idle before it is removed.
func localChatTTL(lc *settings.LocalChat) time.Duration {
	if lc.Temporary && !lc.UntilDone {
		return TempChatIdle
	}
	return LocalIdleTTL
}

// localActivityLocked is the activity of a folder's local project chat.
func (a *App) localActivityLocked(b settings.ProjectBinding) *LocalActivityView {
	st := a.localChatLiveLocked(b)
	return &LocalActivityView{Live: st.live, LiveEndedAt: st.endedAt, Waiting: st.waiting, LastActive: st.last}
}

// discussWaiting counts a discuss caller starting (+1) or ending (-1) its
// wait for a reply in binding pid; the project list shows the change.
func (a *App) discussWaiting(pid string, delta int) {
	a.mu.Lock()
	a.discussWaitingLocked(pid, delta)
	a.mu.Unlock()
	a.changed(pid)
	a.liveChanged()
}

// pinContext holds local binding pid, run by n, from leaving until unpin, as a
// waiting discuss caller does: for a send, after n was picked without a.mu. ok is
// false when it left meanwhile, or is about to. Other contexts need no hold.
func (a *App) pinContext(pid string, n *node.Node) (unpin func(), ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	i := a.bindingIndex(pid)
	switch {
	case pid == LegacyProjectID || i >= 0 && a.s.Bindings[i].ScopeOf() != settings.ProjectScopeLocal:
		return func() {}, true
	case i < 0 || a.projects[pid] == nil || a.projects[pid].n != n || a.retiring[pid]:
		return nil, false
	}
	a.discussWaitingLocked(pid, 1)
	return func() { a.discussWaiting(pid, -1) }, true
}

func (a *App) discussWaitingLocked(pid string, delta int) {
	if a.discussWaiters == nil {
		a.discussWaiters = map[string]int{}
	}
	a.discussWaiters[pid] += delta
	if a.discussWaiters[pid] <= 0 {
		delete(a.discussWaiters, pid)
	}
}

// localChatViewOf is lc's view; nil is a folder's project chat.
func localChatViewOf(lc *settings.LocalChat) LocalChatView {
	if lc == nil {
		return LocalChatView{Scope: ChatScopeProject}
	}
	v := LocalChatView{Topic: lc.Topic, Project: lc.Project, Folder: lc.Folder, Owner: chatOwner(lc), Retired: !lc.Retired.IsZero()}
	switch {
	case lc.Temporary && lc.Project != "":
		v.Scope = ChatScopeProjectTemporary
	case lc.Temporary:
		v.Scope = ChatScopeFolderlessTemporary
	case lc.Project != "":
		v.Scope = ChatScopeProject
	default:
		v.Scope = ChatScopeFolderless
	}
	return v

}

// discussContextLocked picks (or makes) the local context of a discuss
// request: the chat it names, else a new temporary chat, else an agent's own
// chat of its topic (discussOwner), else the topic's shared chat, else the
// folder's project chat. created reports that pid is a binding this call
// added (discuss removes it again when the call fails and it stayed empty).
func (a *App) discussContextLocked(ctx context.Context, req discussRequest, dir string, tree gitwt.Tree) (pid string, created bool, err error) {
	if req.Chat != "" {
		for i, b := range a.s.Bindings {
			if c := a.projects[b.ID]; c != nil && b.ScopeOf() == settings.ProjectScopeLocal && c.n.OwnsChat(req.Chat) {
				if b.Chat != nil && b.Chat.FinishRequested {
					return "", false, node.ErrChatClosed
				}
				if a.retiring[b.ID] {
					return "", false, errUnknownLocalChat // closing: its seats go now
				}
				if b.Chat != nil && !b.Chat.Retired.IsZero() {
					return b.ID, false, a.adoptRetiredLocked(i, discussOwner(req))
				}
				return b.ID, false, a.touchLocalChatLocked(i, req.SessionID)
			}
		}
		return "", false, errUnknownLocalChat
	}
	fresh := req.Temporary || req.UntilDone
	if req.Seat != "" && req.Topic == "" && !fresh {
		// A seat asks in its own chat, wherever its folder is.
		for _, b := range a.s.Bindings {
			if c := a.projects[b.ID]; c != nil && slices.ContainsFunc(c.n.Seats(), func(s node.SeatView) bool { return s.ID == req.Seat }) {
				return b.ID, false, nil
			}
		}
	}
	pid = a.localProjectOfLocked(dir)
	if pid == "" && tree.Linked() {
		pid = a.localProjectOfLocked(tree.Main)
	}
	folderless := pid == "" && !a.projectFolderLocked(dir) && tree.Top == ""
	if req.join && folderless && req.Topic == "" {
		return "", false, errTopicNeeded
	}
	owner := discussOwner(req)
	needChat := owner != nil || req.Topic != "" || fresh || folderless
	now := time.Now()
	if pid == "" && !folderless {
		// A new local project binds the whole work tree, whatever subfolder
		// asks first, and a linked worktree its main checkout (a worktree is
		// a working copy of that project, removed when its work is done); a
		// project folder outside git binds itself.
		root := cmp.Or(tree.Main, dir)
		if needChat {
			// When both caps are full, verify a chat slot can be freed before
			// evicting an existing project for a request that would still fail.
			if err := settings.CanAddBinding(a.s.Bindings, true); err != nil && !a.hasEvictableLocalChatLocked(now) {
				return "", false, err
			}
		}
		if err := settings.CanAddBinding(a.s.Bindings, false); err != nil {
			if !a.retireIdleLocalProjectLocked(now) {
				return "", false, err
			}
		}
		if pid, err = a.addLocalLocked(ctx, root, nil, filepath.Base(root)); err != nil {
			return "", false, err
		}
		created = true
	}
	if !needChat {
		return pid, created, nil
	}
	if !fresh {
		// The routing key: (project, owner, topic) for an agent's own chat,
		// (project, topic) for a shared one.
		best := -1
		for i, b := range a.s.Bindings {
			lc := b.Chat
			if lc == nil || lc.UntilDone || lc.Project != pid || a.projects[b.ID] == nil || !strings.EqualFold(lc.Topic, req.Topic) ||
				!lc.Retired.IsZero() || a.retiring[b.ID] {
				continue
			}
			var mine bool
			if owner != nil {
				o := chatOwner(lc)
				mine = o != nil && sameOwner(*o, *owner)
			} else {
				mine = lc.Topic != "" && lc.Owner == nil
			}
			if mine && (best < 0 || lc.LastUsed.After(a.s.Bindings[best].Chat.LastUsed)) {
				best = i
			}
		}
		if best >= 0 {
			return a.s.Bindings[best].ID, false, a.touchLocalChatLocked(best, req.SessionID)
		}
	}
	if err := settings.CanAddBinding(a.s.Bindings, true); err != nil {
		if !a.retireIdleLocalChatLocked(now) {
			return pid, created, err
		}
	}
	// A temporary chat of no owner says so, for an older build that takes
	// its first session for one (settings.LocalChat.OwnerOf).
	lc := &settings.LocalChat{Temporary: req.Topic == "" || owner != nil, Topic: req.Topic, Owner: owner, Project: pid, Folder: dir,
		LastUsed: time.Now().UTC(), Unowned: owner == nil && req.Topic == "", UntilDone: req.UntilDone}
	if pid != "" {
		lc.Folder = a.bindingDirLocked(pid)
		if tree.Linked() && !within(tree.Top, lc.Folder) {
			// Asked from a linked worktree: its agents work there, not in the
			// main checkout, and the chat leaves with the worktree (the GC).
			lc.Folder = tree.Top
		}
	}
	if req.SessionID != "" {
		lc.Sessions = []string{req.SessionID}
	}
	name := req.Topic
	if name == "" {
		name = "Temporary " + filepath.Base(lc.Folder)
	}
	pid, err = a.addLocalLocked(ctx, "", lc, name)
	return pid, err == nil, err
}

// discussOwner is the agent a discuss request's own chat belongs to: its
// session, or the subagent of it that asks (AgentID: each subagent owns its
// chats and threads; with no agent id the session's own); nil for a person, a
// seat (asking in its own chat) or a request for the project's shared chat.
func discussOwner(req discussRequest) *settings.LocalChatOwner {
	if req.SessionID == "" || req.Seat != "" || req.Shared {
		return nil
	}
	o := &settings.LocalChatOwner{Session: req.SessionID, Provider: req.Source, Agent: req.AgentID}
	if o.Agent != "" {
		o.AgentType = req.AgentType
	}
	return o
}

// sameOwner reports whether a and b are one agent: the same session and
// subagent.
func sameOwner(a, b settings.LocalChatOwner) bool {
	return a.Session == b.Session && a.Agent == b.Agent
}

// addLocalLocked adds a local binding: the project of folder dir, or local
// chat lc (dir ""). name is its shared name when valid.
func (a *App) addLocalLocked(ctx context.Context, dir string, lc *settings.LocalChat, name string) (string, error) {
	pid, err := config.NewProjectID()
	if err != nil {
		return "", err
	}
	secret, err := config.NewProjectSecret()
	if err != nil {
		return "", err
	}
	if name, err = node.NormalizeProjectName(name); err != nil {
		name = "Project " + pid[:8]
	}
	return pid, a.addProjectLocked(ctx, settings.ProjectBinding{ID: pid, Epoch: config.ProjectEpoch, Secret: secret,
		Dir: dir, Scope: settings.ProjectScopeLocal, Chat: lc}, name)
}

// hasSeatPending reports whether any seat of c still holds pending messages.
func hasSeatPending(c *appContext) bool {
	return c != nil && slices.ContainsFunc(c.n.Seats(), func(s node.SeatView) bool { return len(s.Pending) > 0 })
}

// chatHasLiveSession reports whether local chat lc still has a live owner or
// session in live. A retired chat never does.
func chatHasLiveSession(lc *settings.LocalChat, live map[string]map[string]bool) bool {
	if lc == nil || !lc.Retired.IsZero() {
		return false
	}
	if o := chatOwner(lc); o != nil && o.Agent != "" {
		return live[o.Session][o.Agent]
	}
	return slices.ContainsFunc(lc.Sessions, func(s string) bool { _, ok := live[s]; return ok })
}

// localChatEvictTierLocked classifies local chat binding b for eviction at the
// MaxLocalChats cap (or as a child of an evicted local project): lower tiers
// leave first (0 dead clean, 1 dead unread/pending, 2 idle temporary, 3 idle
// shared topic). Live, busy, active UntilDone, FinishRequested with fresh
// unread or pending work, and healthy chats with a live session or
// unread/pending work return ok=false.
func (a *App) localChatEvictTierLocked(b settings.ProjectBinding, now time.Time, live *map[string]map[string]bool) (tier int, last time.Time, ok bool) {
	lc := b.Chat
	if lc == nil || b.ScopeOf() != settings.ProjectScopeLocal || (lc.UntilDone && !lc.FinishRequested) || a.retiring[b.ID] || a.discussWaiters[b.ID] > 0 {
		return 0, time.Time{}, false
	}
	c := a.projects[b.ID]
	if c == nil {
		return 0, time.Time{}, false
	}
	st := localChatState(c, lc)
	if st.waiting || st.running {
		return 0, time.Time{}, false
	}
	retired := !lc.Retired.IsZero()
	gone := folderGone(b.WorkDir())
	pending := hasSeatPending(c)
	age := a.idleAge(now)(st.last)
	if lc.FinishRequested {
		staleUnread := age >= StaleUnreadTTL
		if (st.unread && !staleUnread) || (pending && (!gone || !staleUnread)) {
			return 0, time.Time{}, false
		}
		if !st.unread && !pending {
			return 0, st.last, true
		}
		return 1, st.last, true
	}
	sessionLive := false
	if !retired {
		if *live == nil {
			*live = a.liveAgentsLocked()
		}
		sessionLive = chatHasLiveSession(lc, *live)
	}
	expired := lc.Temporary && !sessionLive && age >= TempChatIdle
	dead := retired || gone || expired
	switch {
	case dead && !st.unread && !pending:
		return 0, st.last, true
	case dead:
		return 1, st.last, true
	case sessionLive || st.unread || pending:
		return 0, time.Time{}, false
	case lc.Temporary:
		return 2, st.last, true
	default:
		return 3, st.last, true
	}
}

// hasEvictableLocalChatLocked reports whether at least one local chat can be
// evicted to free a MaxLocalChats slot.
func (a *App) hasEvictableLocalChatLocked(now time.Time) bool {
	var live map[string]map[string]bool
	for _, b := range a.s.Bindings {
		if _, _, ok := a.localChatEvictTierLocked(b, now, &live); ok {
			return true
		}
	}
	return false
}

// retireIdleLocalProjectLocked makes room for a new project at the MaxProjects
// cap: folder_missing local projects leave first (childless clean, childless
// unread/pending, then with only evictable children), then idle local projects
// (seatless, then with idle seats, then with only evictable child chats),
// tie-broken by least recently used (max activity of the project and its
// children). A network project, a project with a live registered session,
// waiting/running work, healthy unread/pending work, or any protected child
// chat never leaves. When evicting a project with idle children, its children
// leave first so no orphan child binding is ever left behind.
func (a *App) retireIdleLocalProjectLocked(now time.Time) bool {
	type cand struct {
		pid      string
		children []string
		tier     int
		last     time.Time
	}
	var live map[string]map[string]bool
	var cs []cand
	for _, b := range a.s.Bindings {
		c := a.projects[b.ID]
		if b.Chat != nil || b.ScopeOf() != settings.ProjectScopeLocal || c == nil || a.retiring[b.ID] || a.discussWaiters[b.ID] > 0 {
			continue
		}
		st := localChatState(c, nil)
		if st.waiting || st.running || len(c.n.Sessions()) > 0 {
			continue
		}
		gone := folderGone(b.Dir)
		pending := hasSeatPending(c)
		if !gone && (st.unread || pending) {
			continue
		}
		var children []string
		blocked := false
		last := st.last
		for _, o := range a.s.Bindings {
			if o.Chat == nil || o.Chat.Project != b.ID {
				continue
			}
			_, clast, ok := a.localChatEvictTierLocked(o, now, &live)
			if !ok {
				blocked = true
				break
			}
			children = append(children, o.ID)
			if clast.After(last) {
				last = clast
			}
		}
		if blocked {
			continue
		}
		var tier int
		switch {
		case gone && len(children) == 0 && !st.unread && !pending:
			tier = 0
		case gone && len(children) == 0:
			tier = 1
		case gone:
			tier = 2
		case len(children) == 0 && len(c.n.Seats()) == 0:
			tier = 3
		case len(children) == 0:
			tier = 4
		default:
			tier = 5
		}
		cs = append(cs, cand{b.ID, children, tier, last})
	}
	slices.SortFunc(cs, func(x, y cand) int {
		return cmp.Or(cmp.Compare(x.tier, y.tier), x.last.Compare(y.last))
	})
	for _, c := range cs {
		childFailed := false
		for _, cid := range c.children {
			if err := a.leaveProjectLocked(cid); err != nil {
				a.log.Warn("retire idle local project child", "project", c.pid, "child", cid, "err", err)
				childFailed = true
				break
			}
			a.forgetOwnerLocked(cid)
			delete(a.chatLive, cid)
			a.log.Info("idle local chat retired with project", "project", c.pid, "chat", cid)
			go a.events.publish("projects", projectTopic(cid), "status")
		}
		if childFailed {
			continue
		}
		if err := a.leaveProjectLocked(c.pid); err != nil {
			a.log.Warn("retire idle local project", "project", c.pid, "err", err)
			continue
		}
		a.forgetOwnerLocked(c.pid)
		delete(a.chatLive, c.pid)
		a.log.Info("idle local project retired to make room", "project", c.pid, "tier", c.tier)
		go a.events.publish("projects", projectTopic(c.pid), "status")
		return true
	}
	return false
}

// retireIdleLocalChatLocked makes room for a new local chat at the
// MaxLocalChats cap (localChatEvictTierLocked). It reports whether one left.
func (a *App) retireIdleLocalChatLocked(now time.Time) bool {
	type cand struct {
		pid  string
		tier int
		last time.Time
	}
	var live map[string]map[string]bool
	var cs []cand
	for _, b := range a.s.Bindings {
		if tier, last, ok := a.localChatEvictTierLocked(b, now, &live); ok {
			cs = append(cs, cand{b.ID, tier, last})
		}
	}
	slices.SortFunc(cs, func(x, y cand) int {
		return cmp.Or(cmp.Compare(x.tier, y.tier), x.last.Compare(y.last))
	})
	for _, c := range cs {
		if err := a.leaveProjectLocked(c.pid); err != nil {
			a.log.Warn("retire idle local chat", "project", c.pid, "err", err)
			continue
		}
		a.forgetOwnerLocked(c.pid)
		delete(a.chatLive, c.pid)
		a.log.Info("idle local chat retired to make room", "project", c.pid, "tier", c.tier)
		go a.events.publish("projects", projectTopic(c.pid), "status")
		return true
	}
	return false
}

// localProjectOfLocked is the deepest local project holding folder dir, or "".
func (a *App) localProjectOfLocked(dir string) string {
	var pid string
	for _, b := range a.s.Bindings {
		if b.ScopeOf() == settings.ProjectScopeLocal && b.Dir != "" && within(b.Dir, dir) &&
			(pid == "" || len(b.Dir) > len(a.bindingDirLocked(pid))) {
			pid = b.ID
		}
	}
	return pid
}

// projectFolderLocked reports whether a project (of any scope) holds dir.
func (a *App) projectFolderLocked(dir string) bool {
	return slices.ContainsFunc(a.s.Bindings, func(b settings.ProjectBinding) bool { return b.Dir != "" && within(b.Dir, dir) })
}

// maxChatSessions bounds LocalChat.Sessions: the first (the creator) and the
// latest ones are kept.
const maxChatSessions = 16

// touchLocalChatLocked records a new session ("" none) using the local chat
// of binding i; a folder's project binding is left as it is. A known session
// writes nothing: the chat's activity is its messages (localChatState).
func (a *App) touchLocalChatLocked(i int, session string) error {
	if a.s.Bindings[i].Chat == nil || session == "" || slices.Contains(a.s.Bindings[i].Chat.Sessions, session) {
		return nil
	}
	lc := *a.s.Bindings[i].Chat
	lc.LastUsed = time.Now().UTC()
	lc.Sessions = addChatSession(lc.Sessions, session)
	return a.saveLocalChatLocked(i, lc)
}

// addChatSession is list with session, within maxChatSessions.
func addChatSession(list []string, session string) []string {
	list = append(slices.Clone(list), session)
	if len(list) > maxChatSessions {
		list = slices.Delete(list, 1, len(list)-maxChatSessions+1)
	}
	return list
}

// untouchLocalChatLocked takes back the touchLocalChatLocked of session that
// changed the chat of binding pid from before at time at. The sessions others
// recorded since stay, as if session never was there.
func (a *App) untouchLocalChatLocked(pid, session string, before settings.LocalChat, at time.Time) error {
	i := a.bindingIndex(pid)
	if i < 0 || a.s.Bindings[i].Chat == nil {
		return nil
	}
	lc := *a.s.Bindings[i].Chat
	if lc.LastUsed.Equal(at) {
		lc.LastUsed = before.LastUsed
	}
	// What follows session was recorded after it; without it in the list, later
	// ones have displaced it.
	if mine := slices.Index(lc.Sessions, session); mine >= 0 {
		sessions := before.Sessions
		for _, s := range lc.Sessions[mine+1:] {
			if !slices.Contains(sessions, s) {
				sessions = addChatSession(sessions, s)
			}
		}
		lc.Sessions = sessions
	}
	return a.saveLocalChatLocked(i, lc)
}

func (a *App) saveLocalChatLocked(i int, lc settings.LocalChat) error {
	s := a.s
	s.Bindings = slices.Clone(s.Bindings)
	s.Bindings[i].Chat = &lc
	if err := settings.SaveState(a.path, s); err != nil {
		return err
	}
	a.s = s
	return nil
}

// adoptRetiredLocked brings back retired local chat i, continued by id: it
// becomes owner's (nil: an unowned chat, left to the idle GC), and what was
// seen of its old owner is forgotten.
func (a *App) adoptRetiredLocked(i int, owner *settings.LocalChatOwner) error {
	lc := *a.s.Bindings[i].Chat
	lc.Retired, lc.Owner, lc.LastUsed = time.Time{}, owner, time.Now().UTC()
	switch {
	case owner != nil:
		lc.Temporary, lc.Unowned = true, false
		if !slices.Contains(lc.Sessions, owner.Session) {
			lc.Sessions = append(slices.Clone(lc.Sessions), owner.Session)
		}
	case lc.Topic != "":
		lc.Temporary, lc.Unowned = false, false // a person's topic chat is shared
	default:
		lc.Temporary, lc.Unowned = true, true
	}
	if err := a.saveLocalChatLocked(i, lc); err != nil {
		return err
	}
	a.forgetOwnerLocked(a.s.Bindings[i].ID)
	return nil
}

// gcLoop retires the chats of ended owners (retireOwnedChats), collects
// idle and empty local chats (gcLocalChats) and tells the project list of
// chats whose live state changed unseen (checkLive), every retireEvery and
// once at start, until ctx ends.
func (a *App) gcLoop(ctx context.Context) {
	t := time.NewTicker(retireEvery)
	defer t.Stop()
	for {
		now := time.Now()
		a.retireOwnedChats(now)
		a.gcLocalChats(now)
		a.checkLive(now)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// gcLocalChats removes every local binding that nobody used for LocalIdleTTL
// (unused), whatever its kind, and before that, with nothing pending in it (a
// seat's queue or turn, an unread message, a running job, a discuss caller
// waiting):
//   - every retired chat: it stayed for an unread reply alone (retire.go);
//   - an explicit-lifetime chat once its caller finished it and all work drained;
//   - every temporary chat with no seat and no message EmptyChatGrace after
//     its last use, even while its owner lives (a discuss that failed, or
//     one whose seats went);
//   - every temporary chat none of whose sessions is live after TempChatIdle
//     without activity;
//   - every local binding (a project or chat discuss made) whose folder was
//     removed (folderGone), once nothing is held in it either (a seat's
//     messages waiting for a person); a project stays while a chat of it
//     stays. Until then the project list shows it as folder_missing.
//
// Its data goes to .left, as a leave's. An unread reply whose session ended
// (ChatInfo.NeedsHuman) keeps a dead binding for up to StaleUnreadTTL so a
// person can read or reassign it without permanently pinning the cap.
func (a *App) gcLocalChats(now time.Time) {
	a.gcLeave(now, a.gcCandidates(now))
}

// gcCandidates are the contexts, by binding, that gcLocalChats would remove now.
// It reads whole histories, so without a.mu: gcLeave looks again.
func (a *App) gcCandidates(now time.Time) map[string]*appContext {
	a.mu.Lock()
	contexts := map[string]*appContext{}
	bindings := slices.DeleteFunc(slices.Clone(a.s.Bindings), a.gcHeldLocked)
	for _, b := range bindings {
		contexts[b.ID] = a.projects[b.ID]
	}
	live := a.liveAgentsLocked()
	a.mu.Unlock()
	idle := a.idleAge(now)
	for _, b := range bindings {
		if !gcDue(b, contexts[b.ID], live, idle) {
			delete(contexts, b.ID)
		}
	}
	return contexts
}

// gcHeldLocked reports whether binding b is not the GC's: it is not local, its
// seats go, or a caller waits or sends in it.
func (a *App) gcHeldLocked(b settings.ProjectBinding) bool {
	return b.ScopeOf() != settings.ProjectScopeLocal || a.retiring[b.ID] || a.discussWaiters[b.ID] > 0
}

// idleAge counts only time since the last clock jump. Without a recent
// successful sweep or a known activity time, no expiry is safe.
func (a *App) idleAge(now time.Time) func(time.Time) time.Duration {
	steady, ok := a.threads.Steady(now)
	return func(at time.Time) time.Duration {
		if !ok || at.IsZero() {
			return 0
		}
		return min(now.Sub(at), now.Sub(steady))
	}
}

// gcDue reports whether local binding b, run by c, is one to remove now
// (gcLocalChats).
func gcDue(b settings.ProjectBinding, c *appContext, live map[string]map[string]bool, idle func(time.Time) time.Duration) bool {
	lc := b.Chat
	st := localChatState(c, lc)
	if unused(b, c, st, idle) {
		return true
	}
	gone := folderGone(b.WorkDir())
	if lc != nil && lc.UntilDone && !lc.FinishRequested || !gone && (lc == nil || !lc.Temporary && lc.Retired.IsZero()) {
		return false
	}
	if st.waiting || st.running {
		return false
	}
	last := st.last
	if last.IsZero() && lc != nil {
		last = lc.Retired
	}
	staleUnread := idle(last) >= StaleUnreadTTL
	if st.unread && !staleUnread {
		return false
	}
	switch {
	case gone || lc != nil && lc.FinishRequested:
		// Nothing is known of a context that is not running: keep it.
		// Keep a folder_missing local project while a live session is still registered on it.
		return c != nil && (lc != nil || len(c.n.Sessions()) == 0) && (!hasSeatPending(c) || gone && staleUnread)
	case !lc.Retired.IsZero():
		return true
	case c != nil && st.empty && idle(st.last) >= EmptyChatGrace:
		return true
	}
	return idle(st.last) >= TempChatIdle && !chatHasLiveSession(lc, live)
}

// gcLeave removes the bindings of due (gcCandidates) that are still to remove now.
func (a *App) gcLeave(now time.Time, due map[string]*appContext) {
	if len(due) == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	live, idle := a.liveAgentsLocked(), a.idleAge(now)
	var drop []string
	for _, b := range a.s.Bindings {
		if c, ok := due[b.ID]; ok && c == a.projects[b.ID] && !a.gcHeldLocked(b) && gcDue(b, c, live, idle) {
			drop = append(drop, b.ID)
		}
	}
	// A project leaves only with every chat of it, and after its children leave
	// so a failed child leave never strands an orphan.
	drop = slices.DeleteFunc(drop, func(pid string) bool {
		return slices.ContainsFunc(a.s.Bindings, func(b settings.ProjectBinding) bool {
			return b.Chat != nil && b.Chat.Project == pid && !slices.Contains(drop, b.ID)
		})
	})
	isChat := func(pid string) bool {
		i := a.bindingIndex(pid)
		return i >= 0 && a.s.Bindings[i].Chat != nil
	}
	slices.SortStableFunc(drop, func(x, y string) int {
		switch xc, yc := isChat(x), isChat(y); {
		case xc && !yc:
			return -1
		case !xc && yc:
			return 1
		default:
			return 0
		}
	})
	for _, pid := range drop {
		if !isChat(pid) && slices.ContainsFunc(a.s.Bindings, func(b settings.ProjectBinding) bool {
			return b.Chat != nil && b.Chat.Project == pid
		}) {
			continue
		}
		if err := a.leaveProjectLocked(pid); err != nil {
			a.log.Warn("remove local chat", "project", pid, "err", err)
			continue
		}
		a.forgetOwnerLocked(pid)
		delete(a.chatLive, pid)
		a.log.Info("local chat removed", "project", pid)
		go a.events.publish("projects", projectTopic(pid), "status")
	}
}

// unused reports whether local binding b, run by c in state st, was not used for
// LocalIdleTTL (idle: idleAge) and nothing in it runs by itself. Unread messages, joined
// and live sessions do not hold a chat. A folder's project stays while a session
// is live in it or it has settings of its own (and while a chat of it stays:
// gcLocalChats). Of one that does not run, or without a known time, nobody can
// tell.
func unused(b settings.ProjectBinding, c *appContext, st chatState, idle func(time.Time) time.Duration) bool {
	if c == nil || st.runs || st.running || idle(st.used) < LocalIdleTTL {
		return false
	}
	if b.Chat == nil && (len(c.n.Sessions()) > 0 || ownSettings(b, c.n.ProjectMeta())) {
		return false
	}
	closed, err := c.n.Chats(true, false) // one closed just now was used
	return err == nil && !slices.ContainsFunc(closed, func(ci node.ChatInfo) bool {
		return idle(ci.LastAt) < LocalIdleTTL || !ci.ClosedAt.IsZero() && idle(ci.ClosedAt) < LocalIdleTTL
	})
}

// ownSettings reports whether a person set anything of folder project b, whose
// shared meta is m: a new one that discuss makes would not have it.
func ownSettings(b settings.ProjectBinding, m node.ProjectMeta) bool {
	return ownAutonomy(b) || b.StopAgents || b.Alias != "" || b.LaunchMode != "" || len(b.Peers) > 0 || m.Lamport > 1
}

// folderGone reports that folder dir was removed: it does not exist while its
// volume does, so an unplugged drive or an unreachable share is not gone.
func folderGone(dir string) bool {
	if dir == "" {
		return false
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	_, err := os.Stat(filepath.VolumeName(dir) + string(filepath.Separator))
	return err == nil
}

// chatState is what a local chat's context shows now (localChatState).
type chatState struct {
	last time.Time // its last message or use
	// used is last, or when it was made, a seat was added or joined, or a turn of
	// one ended, if later.
	used time.Time
	// waiting: an asked seat's turn runs or is queued.
	waiting bool
	// runs: likewise, not counting messages that wait for a person (seatRuns).
	runs bool
	// running: other work runs in it (an active chat, a job).
	running bool
	unread  bool // an unread message
	empty   bool // no seat and no message
}

// localChatState is the state of local chat lc run by c (nil: not running;
// nothing is known of it). An unreadable chat list counts as running and
// unread: never collect or hide what cannot be read. lc is nil for a
// folder's project chat.
func localChatState(c *appContext, lc *settings.LocalChat) chatState {
	var st chatState
	if lc != nil {
		st.last = lc.LastUsed
	}
	if c == nil {
		return st
	}
	st.used = c.n.ProjectMeta().CreatedAt
	use := func(at time.Time) {
		if at.After(st.used) {
			st.used = at
		}
	}
	seats, stopped := c.n.Seats(), c.n.Stopped()
	for _, s := range seats {
		st.waiting = st.waiting || seatWaits(s)
		st.runs = st.runs || seatRuns(s, stopped)
		use(s.CreatedAt)
		use(s.JoinedAt)
		use(s.LastTurn)
	}
	chats, err := c.n.Chats(false, false)
	if err != nil {
		st.running, st.unread = true, true
		return st
	}
	st.empty = len(seats) == 0
	for _, ci := range chats {
		if ci.LastAt.After(st.last) {
			st.last = ci.LastAt
		}
		st.running = st.running || ci.Active
		st.unread = st.unread || ci.Unread > 0
		st.empty = st.empty && ci.Count == 0
	}
	use(st.last)
	st.running = st.running || c.w != nil && c.w.Busy()
	return st
}

// seatWaits reports whether seat s has work that runs by itself: a turn
// running or queued, or messages a turn will take. Messages whose turns failed
// or that wait past the hop limit (needs_human, paused) wait for a person, so
// they keep no chat live.
func seatWaits(s node.SeatView) bool {
	switch {
	case s.Status == node.SeatRunning || s.TurnQueued:
		return true
	case s.Joined && s.Status == node.SeatOffline:
		return false // its session is gone: nothing runs for it
	case s.Status == node.SeatNeedsHuman || s.Status == node.SeatPaused:
		return false
	}
	return len(s.Pending) > 0
}

// seatRuns reports whether seat s has a turn that runs, or will run by itself:
// unlike for seatWaits, messages for a joined session, a stopped seat or in a
// stopped project wait for their person.
func seatRuns(s node.SeatView, stopped bool) bool {
	return s.Status == node.SeatRunning || s.TurnQueued || !stopped && !s.Stopped && !s.Joined && seatWaits(s)
}

// liveMark is the live state of a local binding last seen by checkLive.
type liveMark struct {
	live    bool
	endedAt time.Time // when it was seen to stop being live
}

// liveChanged asks for a checkLive soon (a node's seats, chats or jobs
// changed); calls while one is pending share it.
func (a *App) liveChanged() {
	if a.liveCheck.CompareAndSwap(false, true) {
		go func() {
			a.liveCheck.Store(false)
			a.checkLive(time.Now())
		}()
	}
}

// checkLive notes the live state of every local binding and tells the
// project list when one changed: a chat stopping to be live records when
// (LiveEndedAt), and the list is told again once its ChatLiveGrace lapsed.
func (a *App) checkLive(now time.Time) {
	a.mu.Lock()
	flipped := a.noteLiveLocked(now)
	a.mu.Unlock()
	if flipped {
		a.events.publish("projects")
	}
}

// noteLiveLocked is checkLive's note of every local binding; it reports
// whether one changed.
func (a *App) noteLiveLocked(now time.Time) bool {
	flipped := false
	seen := map[string]bool{}
	for _, b := range a.s.Bindings {
		if b.ScopeOf() != settings.ProjectScopeLocal {
			continue
		}
		seen[b.ID] = true
		live := a.localChatLiveLocked(b).live
		m, known := a.chatLive[b.ID]
		switch {
		case !known:
		case m.live && !live:
			m.endedAt = now.UTC()
			time.AfterFunc(ChatLiveGrace, func() { a.events.publish("projects") })
			flipped = true
		case !m.live && live:
			m.endedAt = time.Time{}
			flipped = true
		}
		m.live = live
		if a.chatLive == nil {
			a.chatLive = map[string]liveMark{}
		}
		a.chatLive[b.ID] = m
	}
	for pid := range a.chatLive {
		if !seen[pid] {
			delete(a.chatLive, pid)
		}
	}
	return flipped
}

// dropIfEmpty removes local binding pid when nothing is in it (no seat, no
// message, no chat of it, nothing pending, no discuss caller waiting): what a failed discuss
// created. A concurrent discuss that routed into it meanwhile keeps it.
func (a *App) dropIfEmpty(pid string) {
	a.mu.Lock()
	i := a.bindingIndex(pid)
	drop := i >= 0 && a.discussWaiters[pid] == 0 && !a.retiring[pid] &&
		!slices.ContainsFunc(a.s.Bindings, func(b settings.ProjectBinding) bool { return b.Chat != nil && b.Chat.Project == pid })
	if drop {
		c := a.projects[pid]
		st := localChatState(c, a.s.Bindings[i].Chat)
		drop = c != nil && st.empty && !st.waiting && !st.running && !st.unread
	}
	if drop {
		if err := a.leaveProjectLocked(pid); err != nil {
			a.log.Warn("remove empty local binding", "project", pid, "err", err)
			drop = false
		} else {
			a.forgetOwnerLocked(pid)
			delete(a.chatLive, pid)
		}
	}
	a.mu.Unlock()
	if drop {
		a.events.publish("projects", projectTopic(pid), "status")
	}
}

// chatOwner is the agent local chat lc belongs to (settings.LocalChat.Owner);
// nil for a shared chat or none.
func chatOwner(lc *settings.LocalChat) *settings.LocalChatOwner {
	if lc == nil {
		return nil
	}
	return lc.Owner
}

// migrateChatOwners makes the owner of every temporary chat of a build
// before owners were stored explicit: the session that made it
// (settings.LocalChat.OwnerOf, which reads Unowned and Sessions[0]). changed
// reports any.
func migrateChatOwners(s settings.Settings) (out settings.Settings, changed bool) {
	for i, b := range s.Bindings {
		if b.Chat == nil || b.Chat.Owner != nil {
			continue
		}
		o := b.Chat.OwnerOf()
		if o == nil {
			continue
		}
		if !changed {
			s.Bindings = slices.Clone(s.Bindings)
		}
		lc := *b.Chat
		lc.Owner, changed = o, true
		s.Bindings[i].Chat = &lc
	}
	return s, changed
}
