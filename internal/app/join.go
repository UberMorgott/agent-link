package app

import (
	"cmp"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/UberMorgott/agent-link/internal/gitwt"
	"github.com/UberMorgott/agent-link/internal/node"
	"github.com/UberMorgott/agent-link/internal/settings"
)

// Joining the shared local chat (node.JoinSeat): an open Claude Code, Codex or
// Gemini session becomes its own seat of the folder's shared local chat, or of
// the project's shared chat of a topic. The session is then registered in that
// chat's context too, beside the one its folder picks: joinedContexts keeps
// every later registration there, so its hooks and wakes reach it in each
// chat it joined.

// joinRequest is the body of POST /join.
type joinRequest struct {
	Folder    string `json:"folder"` // default: the session's own
	Cwd       string `json:"cwd"`    // where it runs, for a session not registered
	Topic     string `json:"topic"`
	SessionID string `json:"session_id"`
	Source    string `json:"source"` // the session's provider
	// Seat and AgentID: the caller is a turn agent-link runs, or a subagent of
	// the session. Neither is the open session itself: refused.
	Seat    string `json:"seat"`
	AgentID string `json:"agent_id"`
}

// joinResult is the answer of POST /join: the chat, the session's seat and
// whom it can ask there.
type joinResult struct {
	Project      string            `json:"project"`
	Chat         string            `json:"chat"`
	Topic        string            `json:"topic,omitempty"`
	Seat         string            `json:"seat"`
	Label        string            `json:"label"`
	Participants []joinParticipant `json:"participants"`
	// Language tells the agent how to write there (node.LanguageRule).
	Language string `json:"language"`
}

type joinParticipant struct {
	Seat     string `json:"seat"`
	Label    string `json:"label"`
	Provider string `json:"provider"`
	Status   string `json:"status"`
	Joined   bool   `json:"joined,omitempty"`
	// TurnQueued: its turn (status running) waits for a free run slot.
	TurnQueued bool `json:"turn_queued,omitempty"`
	Self       bool `json:"self,omitempty"`
	New        bool `json:"new,omitempty"` // added by this call (invite)
}

// chatPlace is a caller in a local chat: its seat of the chat of binding pid.
type chatPlace struct {
	pid, topic string
	n          *node.Node
	chat, seat string
	dir        string // the folder it joined from, "" when it took part already
	// record saves a caller that just joined among the chat's sessions, which
	// keep the chat (localChatEvictTierLocked): before the call succeeds, once
	// nothing refuses it. nil when it took part already.
	record func() error
}

// view is the place as the API answers it, with everyone in the chat.
func (p chatPlace) view() joinResult {
	out := joinResult{Project: p.pid, Chat: p.chat, Topic: p.topic, Seat: p.seat, Language: node.LanguageRule}
	for _, s := range p.n.Seats() {
		if s.ID == p.seat {
			out.Label = s.Label
		}
		out.Participants = append(out.Participants, joinParticipant{Seat: s.ID, Label: s.Label, Provider: s.Provider, Status: s.Status,
			Joined: s.Joined, TurnQueued: s.TurnQueued, Self: s.ID == p.seat})
	}
	return out
}

// errTopicNeeded: a folder outside every project has no shared chat of its own.
var errTopicNeeded = errors.New("a session outside project folders joins a topic")

// joinCaller checks that a join or leave comes from an open session itself; it
// answers the request and reports false when not.
func joinCaller(w http.ResponseWriter, session, seat, agent string) bool {
	switch {
	case seat != "":
		writeAgentError(w, http.StatusConflict, "join_managed")
	case session == "":
		writeAgentError(w, http.StatusBadRequest, "join_no_session")
	case agent != "":
		writeAgentError(w, http.StatusConflict, "join_subagent")
	default:
		return true
	}
	return false
}

// join serves POST /join: the calling open session joins the shared local chat.
// Joining again changes nothing.
func (a *App) join(w http.ResponseWriter, r *http.Request) {
	var req joinRequest
	if !decodeAgent(w, r, &req) || !joinCaller(w, req.SessionID, req.Seat, req.AgentID) {
		return
	}
	a.joinShared(w, r, req, func(p chatPlace) bool {
		if err := p.record(); err != nil {
			a.agentFailed(w, "add session to local chat", err)
			return false
		}
		writeJSON(w, p.view())
		return true
	})
}

// joinShared joins the open session of req (joinCaller) to the shared local
// chat and runs then there, under the chat's discussLock, which records the
// session (chatPlace.record) and answers the request; a refused join is
// answered here. When then reports false, what this call made goes again: the
// session's seat, its record and the chat.
func (a *App) joinShared(w http.ResponseWriter, r *http.Request, req joinRequest, then func(chatPlace) bool) {
	provider, known := node.ParseProvider(req.Source)
	req.Topic = strings.TrimSpace(req.Topic)
	if !known || !settings.ValidAlias(req.Topic) {
		writeAgentError(w, http.StatusBadRequest, "bad_request")
		return
	}
	managed, unknown := a.managedSession(req.SessionID)
	switch {
	case managed:
		writeAgentError(w, http.StatusConflict, "join_managed")
		return
	case unknown != "":
		writeAgentError(w, http.StatusConflict, "join_unknown", "{project}", unknown)
		return
	}
	// Before the owner lock, which other sessions share: this may take a while.
	release, err := a.takeThread(r.Context(), req.SessionID)
	switch {
	case errors.Is(err, errThreadArchived):
		a.log.Warn("bring a joining session's thread back from the archive", "session", req.SessionID, "err", err)
		writeAgentError(w, http.StatusConflict, "join_archived")
		return
	case err != nil:
		writeAgentError(w, http.StatusConflict, "join_archiving")
		return
	}
	defer release()
	// Under the session's owner lock, like its registrations: a leave or a
	// retirement of its chats does not run in between.
	mu := a.ownerLock(req.SessionID)
	mu.Lock()
	defer mu.Unlock()
	folder := a.joinFolder(req)
	if folder == "" {
		writeAgentError(w, http.StatusBadRequest, "session_folder")
		return
	}
	dir := filepath.Clean(folder)
	if st, err := os.Stat(dir); err != nil || !filepath.IsAbs(dir) || !st.IsDir() {
		writeAgentError(w, http.StatusBadRequest, "dir")
		return
	}
	tree := gitwt.Of(r.Context(), dir)
	joined := false
	a.mu.Lock()
	before := slices.Clone(a.s.Bindings)
	// Without the session: a refused join must not leave it in the chat (below).
	pid, created, err := a.discussContextLocked(r.Context(), discussRequest{Topic: req.Topic, Shared: true, join: true}, dir, tree)
	c := a.projects[pid]
	if created {
		// The folder's project, when this call made it for the topic's chat.
		parent := ""
		if lc := a.s.Bindings[a.bindingIndex(pid)].Chat; lc != nil && !slices.ContainsFunc(before, func(b settings.ProjectBinding) bool { return b.ID == lc.Project }) {
			parent = lc.Project
		}
		// Before the hold's defer: it must be over by then (dropIfEmpty).
		defer func() {
			if !joined {
				a.dropIfEmpty(pid)
				a.dropIfEmpty(parent)
			}
		}()
	}
	if err == nil {
		// Hold the binding until the session is in it (discuss).
		a.discussWaitingLocked(pid, 1)
		defer a.discussWaiting(pid, -1)
	}
	a.mu.Unlock()
	switch {
	case errors.Is(err, errTopicNeeded):
		writeAgentError(w, http.StatusBadRequest, "join_topic")
		return
	case err != nil:
		a.agentFailed(w, "join project", err)
		return
	case c == nil:
		writeAgentError(w, http.StatusServiceUnavailable, "not_running")
		return
	}
	chat, err := c.n.NewProjectChat(nil)
	if err != nil {
		a.agentFailed(w, "join chat", err)
		return
	}
	dl := a.discussLock(pid)
	dl.Lock()
	defer dl.Unlock()
	_, live := c.n.SessionLive(req.SessionID)
	member := c.n.JoinedSeat(req.SessionID) != ""
	seat, err := c.n.JoinSeat(provider, req.SessionID)
	switch {
	case errors.Is(err, node.ErrSessionManaged):
		writeAgentError(w, http.StatusConflict, "join_managed")
		return
	case errors.Is(err, node.ErrSeatLimit):
		writeAgentError(w, http.StatusConflict, "join_full")
		return
	case err != nil:
		a.agentFailed(w, "join chat", err)
		return
	}
	if err := a.registerJoined(c.n, req.SessionID, provider, dir); err != nil {
		// The seat stays: the session's next registration reaches it.
		a.log.Warn("register a joined session", "session", req.SessionID, "project", pid, "err", err)
	}
	a.changed(pid)
	var unrecord func() error // under App.mu; nil: nothing recorded
	record := func() error {
		a.mu.Lock()
		defer a.mu.Unlock()
		i := a.bindingIndex(pid)
		if i < 0 || a.s.Bindings[i].Chat == nil || slices.Contains(a.s.Bindings[i].Chat.Sessions, req.SessionID) {
			return nil
		}
		before := *a.s.Bindings[i].Chat
		if err := a.touchLocalChatLocked(i, req.SessionID); err != nil {
			return err
		}
		at := a.s.Bindings[i].Chat.LastUsed
		unrecord = func() error { return a.untouchLocalChatLocked(pid, req.SessionID, before, at) }
		return nil
	}
	joined = then(chatPlace{pid: pid, topic: req.Topic, n: c.n, chat: chat.ID, seat: seat.ID, dir: dir, record: record})
	if joined {
		return
	}
	if unrecord != nil { // refused after all: the message could not be sent
		a.mu.Lock()
		err := unrecord()
		a.mu.Unlock()
		if err != nil {
			a.log.Warn("take back a join", "session", req.SessionID, "project", pid, "err", err)
		}
	}
	if member {
		return
	}
	if err := c.n.UndoSeat(seat.ID); err != nil && !errors.Is(err, node.ErrUnknownSeat) {
		a.log.Warn("take back a join", "session", req.SessionID, "project", pid, "err", err)
	}
	if !live {
		if err := c.n.EndSession(req.SessionID); err != nil && !errors.Is(err, node.ErrUnknownSession) {
			a.log.Warn("take back a join", "session", req.SessionID, "project", pid, "err", err)
		}
	}
	a.changed(pid)
}

// joinFolder is the folder req joins from: the one it names, else its session's.
func (a *App) joinFolder(req joinRequest) string {
	return cmp.Or(strings.TrimSpace(req.Folder), a.sessionFolder(req.SessionID), req.Cwd)
}

// managedSession reports whether session sid is a seat agent-link runs itself
// in any context: it is no open session of a person (node.JoinSeat tells it for
// its own node alone). A project that does not run is asked through its stored
// seats, which it resumes once it does; unknown names one whose seats cannot be
// read.
func (a *App) managedSession(sid string) (managed bool, unknown string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	has := func(c *appContext) bool { return slices.Contains(c.n.SeatSessions(), sid) && c.n.JoinedSeat(sid) == "" }
	if a.legacy != nil && has(a.legacy) {
		return true, ""
	}
	for _, b := range a.s.Bindings {
		if c := a.projects[b.ID]; c != nil {
			if has(c) {
				return true, ""
			}
			continue
		}
		stored, err := node.StoredManagedSession(a.projectDir(b.ID), sid)
		if stored {
			return true, ""
		}
		if err != nil {
			a.log.Warn("seats of a project that does not run", "project", b.ID, "err", err)
			topic, folder := "", b.WorkDir()
			if b.Chat != nil {
				topic = b.Chat.Topic
			}
			if folder != "" {
				folder = filepath.Base(folder)
			}
			unknown = cmp.Or(b.Alias, topic, folder, b.ID)
		}
	}
	return false, unknown
}

// registerJoined makes joined session sid live in n now: as it is registered in
// the context where it was active last (lastSession), else (its hooks do not
// run) from folder, taking its messages at its next event.
func (a *App) registerJoined(n *node.Node, sid, provider, folder string) error {
	if _, live := n.SessionLive(sid); live {
		return nil
	}
	if from, _ := a.lastSession(sid); from != nil {
		if ok, err := n.AdoptSession(from, sid); ok || err != nil {
			return err
		}
	}
	req := node.SessionRequest{SessionID: sid, Provider: provider, Folder: folder}
	if o, ok := a.openAgySession(sid); ok && provider == node.ProviderAgy {
		req = o
	}
	_, err := n.RegisterSession(req)
	return err
}

// openAgySession is an open Gemini session's last registration.
type openAgySession struct {
	req node.SessionRequest
	at  time.Time
}

// maxOpenAgy bounds App.openAgy; the ones heard longest ago go first.
const maxOpenAgy = 64

// registerAgy serves POST /sessions for a Gemini session: it is live only in
// the chats it joined. Anywhere else its registration would take a folder's
// messages, which it was never asked to read; it is only kept for a join, which
// needs its folder. The caller holds the session's owner lock.
func (a *App) registerAgy(w http.ResponseWriter, r *http.Request, req node.SessionRequest) {
	if req.SessionID == "" || len(req.SessionID) > 128 || !filepath.IsAbs(req.Folder) {
		writeAgentError(w, http.StatusBadRequest, "bad_request")
		return
	}
	a.mu.Lock()
	if a.openAgy == nil {
		a.openAgy = map[string]openAgySession{}
	}
	a.openAgy[req.SessionID] = openAgySession{req, time.Now()}
	if len(a.openAgy) > maxOpenAgy {
		oldest := req.SessionID
		for id, o := range a.openAgy {
			if o.at.Before(a.openAgy[oldest].at) {
				oldest = id
			}
		}
		delete(a.openAgy, oldest)
	}
	a.mu.Unlock()
	if chats := joinedContexts(a.routeContexts(), req.SessionID); len(chats) > 0 {
		registerInChats(w, r, chats)
		return
	}
	writeJSON(w, node.Session{SessionID: req.SessionID, Provider: req.Provider, Folder: req.Folder})
}

// openAgySession is what Gemini session sid last registered with.
func (a *App) openAgySession(sid string) (node.SessionRequest, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	o, ok := a.openAgy[sid]
	return o.req, ok
}

// leaveChat serves POST /leave: the calling session leaves the shared local chats
// it joined (chat: that one). Its messages there stay in history.
func (a *App) leaveChat(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SessionID string `json:"session_id"`
		Seat      string `json:"seat"`
		AgentID   string `json:"agent_id"`
		Chat      string `json:"chat"`
	}
	if !decodeAgent(w, r, &req) || !joinCaller(w, req.SessionID, req.Seat, req.AgentID) {
		return
	}
	mu := a.ownerLock(req.SessionID)
	mu.Lock()
	defer mu.Unlock()
	type left struct {
		Project string `json:"project"`
		Label   string `json:"label"`
	}
	out := []left{}
	ctxs := a.routeContexts()
	for _, c := range joinedContexts(ctxs, req.SessionID) {
		if req.Chat != "" && !c.n.OwnsChat(req.Chat) {
			continue
		}
		seat := c.n.JoinedSeat(req.SessionID)
		label, agy := "", false
		for _, s := range c.n.Seats() {
			if s.ID == seat {
				label, agy = s.Label, s.Provider == node.ProviderAgy
			}
		}
		if err := c.n.RemoveSeat(seat); err != nil && !errors.Is(err, node.ErrUnknownSeat) {
			a.agentFailed(w, "leave chat", err)
			return
		}
		if agy { // never registered but where it joined (registerAgy)
			if err := c.n.EndSession(req.SessionID); err != nil && !errors.Is(err, node.ErrUnknownSession) {
				a.log.Warn("end a session that left", "session", req.SessionID, "project", c.id, "err", err)
			}
		}
		// Registered here only because it joined: over, when it lives elsewhere.
		folder := a.sessionFolder(req.SessionID)
		if own, rerr := route(ctxs, selector{folder: folder}); rerr == nil && own.id != c.id && (c.chat == nil || !slices.Contains(c.chat.Sessions, req.SessionID)) {
			if _, live := own.n.SessionLive(req.SessionID); live {
				if err := c.n.EndSession(req.SessionID); err != nil && !errors.Is(err, node.ErrUnknownSession) {
					a.log.Warn("end a session that left", "session", req.SessionID, "project", c.id, "err", err)
				}
			}
		}
		a.changed(c.id)
		out = append(out, left{Project: c.id, Label: label})
	}
	if len(out) == 0 {
		writeAgentError(w, http.StatusNotFound, "not_joined")
		return
	}
	writeJSON(w, map[string]any{"left": out})
}

// joinedContexts is the contexts of ctxs session joined (node.JoinSeat).
func joinedContexts(ctxs []routeCtx, session string) []routeCtx {
	var out []routeCtx
	for _, c := range ctxs {
		if c.n.JoinedSeat(session) != "" {
			out = append(out, c)
		}
	}
	return out
}

// lastSession is where live session sid was active last (nil: in no context):
// one that moved to another folder stays registered in the former's too until
// that expires. LastActive tells, not LastSeen, which the node itself renews
// (keepPinned). A registration that names the chat's folder instead of the
// session's (node.Session.Guest) counts only when there is no other.
func (a *App) lastSession(sid string) (*node.Node, node.Session) {
	var from *node.Node
	var last node.Session
	for _, c := range a.routeContexts() {
		s, ok := c.n.SessionLive(sid)
		if ok && (from == nil || last.Guest && !s.Guest || last.Guest == s.Guest && s.LastActive.After(last.LastActive)) {
			from, last = c.n, s
		}
	}
	return from, last
}

// sessionFolder is the folder live session sid works in, "" for a session no
// context has.
func (a *App) sessionFolder(sid string) string {
	from, s := a.lastSession(sid)
	if from == nil || s.Guest {
		if o, ok := a.openAgySession(sid); ok {
			return o.Folder
		}
	}
	return s.Folder
}
