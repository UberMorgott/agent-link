package app

import (
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/UberMorgott/agent-link/internal/gitwt"
	"github.com/UberMorgott/agent-link/internal/node"
	"github.com/UberMorgott/agent-link/internal/settings"
)

// Inviting agents into a shared local chat: the caller joins it by the same
// call (joinShared), everyone it names is asked there in one message, and an
// agent nobody of the chat is gets a seat agent-link runs. An open session that
// did not join is never pulled in: that would interrupt its person's work.

// inviteRequest is the body of POST /invite. Seat is allowed here: a turn
// agent-link runs invites into the chat it runs in.
type inviteRequest struct {
	joinRequest
	With []string `json:"with"` // providers
	Body string   `json:"body"`
	Chat string   `json:"chat"` // a chat the session joined already
}

// inviteResult is the answer of POST /invite: the chat as join tells it, the
// message and how it reaches the asked ones.
type inviteResult struct {
	joinResult
	ID           string              `json:"id"`
	SeatDelivery []node.SeatDelivery `json:"seat_delivery,omitempty"`
	HoldReason   string              `json:"hold_reason,omitempty"`
	Note         string              `json:"note,omitempty"`
	// Repeated: the same call was made moments ago; nothing was posted again.
	Repeated bool `json:"repeated,omitempty"`
}

// inviteRepeat is how long the same invite of the same caller is taken for a
// retry of a tool call whose answer was lost.
const inviteRepeat = 2 * time.Minute

// inviteKey is the hash of everything an invite call says.
type inviteKey [sha256.Size]byte

// inviteCall is one invite and its retries, which wait for each other on mu.
type inviteCall struct {
	at  time.Time // of the first one
	mu  sync.Mutex
	out *inviteResult // nil until one succeeded
}

// inviteOnce is the call req belongs to.
func (a *App) inviteOnce(req inviteRequest, with []string) *inviteCall {
	key := inviteKey(sha256.Sum256(fmt.Appendf(nil, "%q", []string{req.Seat, req.SessionID, strings.Join(with, ","), req.Body, req.Topic, req.Chat, req.Folder})))
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.invites == nil {
		a.invites = map[inviteKey]*inviteCall{}
	}
	for k, c := range a.invites {
		if now.Sub(c.at) > inviteRepeat {
			delete(a.invites, k)
		}
	}
	c := a.invites[key]
	if c == nil {
		c = &inviteCall{at: now}
		a.invites[key] = c
	}
	return c
}

// invite serves POST /invite.
func (a *App) invite(w http.ResponseWriter, r *http.Request) {
	var req inviteRequest
	if !decode(w, r, &req) {
		return
	}
	req.Topic, req.Chat = strings.TrimSpace(req.Topic), strings.TrimSpace(req.Chat)
	var with []string
	for _, name := range req.With {
		provider, known := node.ParseProvider(strings.ToLower(strings.TrimSpace(name)))
		if !known {
			writeCodedError(w, http.StatusBadRequest, "invite_with")
			return
		}
		if !slices.Contains(with, provider) {
			with = append(with, provider)
		}
	}
	switch {
	case req.AgentID != "":
		writeCodedError(w, http.StatusConflict, "join_subagent")
		return
	case req.SessionID == "" && req.Seat == "":
		writeCodedError(w, http.StatusBadRequest, "join_no_session")
		return
	case len(with) == 0:
		writeCodedError(w, http.StatusBadRequest, "invite_with")
		return
	case strings.TrimSpace(req.Body) == "":
		writeCodedError(w, http.StatusBadRequest, "empty_body")
		return
	case req.Topic != "" && req.Chat != "":
		writeCodedError(w, http.StatusBadRequest, "invite_chat")
		return
	}
	call := a.inviteOnce(req, with)
	call.mu.Lock()
	defer call.mu.Unlock()
	if out := call.out; out != nil && a.seatIn(out.Project, out.Seat) {
		again := *out
		again.Repeated = true
		writeJSON(w, again)
		return
	}
	post := func(p chatPlace) bool { //nolint:contextcheck // the seats' turns outlive the request and run under the node's own context
		out := a.inviteInto(w, p, req, with)
		if out == nil {
			return false
		}
		call.out = out
		writeJSON(w, out)
		return true
	}
	if req.Seat == "" {
		// A turn agent-link runs may not say so (Codex filters the environment of
		// its MCP servers): its session does.
		req.Seat = a.managedSeat(req.SessionID)
	}
	if req.Seat == "" && req.Chat == "" {
		a.joinShared(w, r, req.joinRequest, post)
		return
	}
	a.inviteFrom(w, r, req, post)
}

// seatIn reports whether seat is still in the chat of binding pid.
func (a *App) seatIn(pid, seat string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.projects[pid]
	return c != nil && slices.ContainsFunc(c.n.Seats(), func(s node.SeatView) bool { return s.ID == seat })
}

// managedSeat is the seat agent-link runs as session sid, "" for none.
func (a *App) managedSeat(sid string) string {
	for _, c := range a.routeContexts() {
		for _, s := range c.n.Seats() {
			if s.SessionID == sid && !s.Joined {
				return s.ID
			}
		}
	}
	return ""
}

// inviteFrom runs post where the caller of req takes part already: the chat its
// seat runs in, else the one it names and joined.
func (a *App) inviteFrom(w http.ResponseWriter, r *http.Request, req inviteRequest, post func(chatPlace) bool) {
	if req.Seat == "" { // no leave in between (joinShared)
		mu := a.ownerLock(req.SessionID)
		mu.Lock()
		defer mu.Unlock()
	}
	var p chatPlace
	for _, c := range a.routeContexts() {
		if c.scope != settings.ProjectScopeLocal {
			continue
		}
		seat := ""
		if req.Seat == "" {
			if c.n.OwnsChat(req.Chat) {
				seat = c.n.JoinedSeat(req.SessionID)
			}
		} else if slices.ContainsFunc(c.n.Seats(), func(s node.SeatView) bool { return s.ID == req.Seat }) {
			seat = req.Seat
		}
		if seat != "" {
			p = chatPlace{pid: c.id, n: c.n, seat: seat}
			if c.chat != nil {
				p.topic = c.chat.Topic
			}
			break
		}
	}
	switch {
	case p.n == nil:
		writeCodedError(w, http.StatusNotFound, "not_joined")
		return
	case req.Seat != "" && (req.Topic != "" || req.Chat != "" && !p.n.OwnsChat(req.Chat)):
		writeCodedError(w, http.StatusBadRequest, "invite_chat")
		return
	}
	chat, err := p.n.NewProjectChat(nil)
	if err != nil {
		a.failed(w, "invite chat", err)
		return
	}
	p.chat = chat.ID
	pick := discussRequest{Chat: p.chat, Seat: req.Seat, Shared: true}
	if req.Seat == "" {
		pick.SessionID = req.SessionID // a seat's session is none of the people's the chat lives for
	}
	a.mu.Lock()
	pid, _, err := a.discussContextLocked(r.Context(), pick, "", gitwt.Tree{})
	if err == nil {
		a.discussWaitingLocked(pid, 1)
		defer a.discussWaiting(pid, -1)
	}
	a.mu.Unlock()
	switch {
	case errors.Is(err, errUnknownLocalChat):
		writeCodedError(w, http.StatusNotFound, "not_found")
	case err != nil:
		a.failed(w, "invite chat", err)
	default:
		post(p)
	}
}

// inviteInto asks one agent of each provider of with, or every open session of
// it that joined, in the chat of p with one message; a provider no one but the
// caller is of gets a new seat. nil: it answered the error and took the seats
// it added out again.
func (a *App) inviteInto(w http.ResponseWriter, p chatPlace, req inviteRequest, with []string) *inviteResult {
	mu := a.discussLock(p.pid) // as discuss: no two calls add the same agent
	mu.Lock()
	defer mu.Unlock()
	var ask, added []string
	undo := func() {
		for _, seat := range added {
			if err := p.n.RemoveSeat(seat); err != nil && !errors.Is(err, node.ErrUnknownSeat) {
				a.log.Warn("invite: remove the new seat", "seat", seat, "err", err)
			}
		}
	}
	for _, provider := range with {
		seats := seatsToInvite(p.n, provider, p.seat)
		if len(seats) == 0 {
			// It starts once the message is queued for it (discuss).
			view, err := p.n.AddSeat(node.SeatRequest{Provider: provider, Defer: true})
			if err != nil {
				undo()
				if errors.Is(err, node.ErrSeatLimit) {
					writeCodedError(w, http.StatusConflict, "join_full")
				} else {
					a.failed(w, "invite agent", err)
				}
				return nil
			}
			added = append(added, view.ID)
			seats = []string{view.ID}
		}
		ask = append(ask, seats...)
	}
	m, err := p.n.SendRequest(node.SendRequest{ChatID: p.chat, Body: req.Body, Folder: p.dir, SessionID: req.SessionID, Seat: req.Seat,
		AuthorKind: node.AuthorAgent, AskSeats: ask})
	if m.ID == "" {
		undo()
		a.failed(w, "invite message", err)
		return nil
	}
	if err != nil { // sent; the seats' queue is saved again later
		a.log.Warn("invite message", "id", m.ID, "err", err)
	}
	for _, seat := range added {
		if _, err := p.n.StartSeat(seat, false); err != nil {
			a.log.Warn("start an invited seat", "seat", seat, "err", err)
		}
	}
	a.changed(p.pid)
	sent := p.n.SendResult(m)
	out := &inviteResult{joinResult: p.view(), ID: m.ID, SeatDelivery: sent.SeatDelivery, HoldReason: m.HoldReason,
		Note: cmp.Or(holdNote(m.HoldReason), sent.Note)}
	for i, s := range out.Participants {
		out.Participants[i].New = slices.Contains(added, s.Seat)
	}
	return out
}

// seatsToInvite is who of provider is asked but self: the open sessions that
// joined, all of them, else a seat agent-link runs. A session that would wait
// for its person (closed, or nothing wakes it) does not count: an invite needs
// no one at a window. Unlike a discuss (node.DiscussSeat) the caller waits for
// no one, so one that waits for an answer itself, or is busy in the same
// chain, is asked too: it answers next.
func seatsToInvite(n *node.Node, provider, self string) []string {
	var joined, managed []string
	for _, s := range n.Seats() {
		switch {
		case s.ID == self || s.Provider != provider || s.Joined && !n.AnswersAlone(s.SessionID):
		case s.Joined:
			joined = append(joined, s.ID)
		case managed == nil:
			managed = []string{s.ID}
		}
	}
	if joined != nil {
		return joined
	}
	return managed
}
