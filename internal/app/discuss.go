package app

import (
	"cmp"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/UberMorgott/agent-link/internal/gitwt"
	"github.com/UberMorgott/agent-link/internal/humantime"
	"github.com/UberMorgott/agent-link/internal/node"
	"github.com/UberMorgott/agent-link/internal/settings"
)

// maxDiscussWait bounds a caller's wait for an answer.
const maxDiscussWait = 15 * time.Minute

// discussRequest is the body of POST /discuss.
type discussRequest struct {
	Folder    string `json:"folder"`
	Provider  string `json:"provider"`
	Body      string `json:"body"`
	SessionID string `json:"session_id"`
	Source    string `json:"source"`
	Seat      string `json:"seat"`
	// Agent: the caller is an agent (an MCP or native tool call) even when it
	// names no session: never recorded as a person.
	Agent bool `json:"agent"`
	// AgentID and AgentType: the subagent of the session that asks
	// (node.SendRequest.AgentID); its hooks take the reply while it lives.
	AgentID   string `json:"agent_id"`
	AgentType string `json:"agent_type"`
	// Chat continues a local chat by id; Topic names a chat of the caller
	// (with Shared, of the project); Temporary starts a new temporary chat.
	// At most one of them.
	Chat      string `json:"chat"`
	Topic     string `json:"topic"`
	Temporary bool   `json:"temporary"`
	UntilDone bool   `json:"until_done"`
	// Shared: an agent asks in the project's shared chat (the folder's
	// project chat, or the Topic's persistent chat) instead of its own.
	Shared bool `json:"shared"`
	// Wait: how long the caller will wait for the answer (GET /discuss/reply),
	// a Go duration; "" when it does not.
	Wait string `json:"wait"`
	// join: a session joins the shared chat (App.join), it asks nothing.
	join bool
}

// discuss posts to this machine's private agent chat for the caller: for an
// agent session its own chat (of the folder's project, or of no project), for
// a person the folder's project chat (a network project bound to the same
// folder has a separate one), else the chat the request names (localchats.go).
func (a *App) discuss(w http.ResponseWriter, r *http.Request) {
	var req discussRequest
	if !decode(w, r, &req) {
		return
	}
	req.UntilDone = req.UntilDone || r.URL.Path == "/discuss/until-done"
	req.Topic = strings.TrimSpace(req.Topic)
	provider, known := node.ParseProvider(req.Provider)
	req.Provider = provider
	source, knownSource := node.ParseProvider(req.Source)
	if req.Folder == "" && req.SessionID != "" {
		// A caller that knows no folder (Gemini's MCP server) asks from its
		// session's.
		if req.Folder = a.sessionFolder(req.SessionID); req.Folder == "" {
			writeCodedError(w, http.StatusBadRequest, "session_folder")
			return
		}
	}
	wait, werr := time.ParseDuration(cmp.Or(req.Wait, "0"))
	dir, err := filepath.Abs(strings.TrimSpace(req.Folder))
	picks := 0
	for _, set := range []bool{req.Chat != "", req.Topic != "", req.Temporary, req.UntilDone} {
		if set {
			picks++
		}
	}
	if err != nil || werr != nil || wait > maxDiscussWait || !filepath.IsAbs(req.Folder) || strings.TrimSpace(req.Body) == "" ||
		!known || (req.Source != "" && !knownSource) ||
		(req.SessionID == "") != (req.Source == "") || picks > 1 || !settings.ValidAlias(req.Topic) ||
		(req.Shared && (req.Chat != "" || req.Temporary || req.UntilDone)) || !validAgentRef(req.AgentID, req.AgentType) {
		writeCodedError(w, http.StatusBadRequest, "bad_request")
		return
	}
	req.Source = source
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() {
		writeCodedError(w, http.StatusBadRequest, "dir")
		return
	}
	// git is asked before the lock: a linked worktree joins its main
	// checkout's project.
	tree := gitwt.Of(r.Context(), dir)
	a.mu.Lock()
	pid, created, err := a.discussContextLocked(r.Context(), req, dir, tree)
	c := a.projects[pid]
	posted := false
	if created {
		defer func() {
			if !posted {
				a.dropIfEmpty(pid)
			}
		}()
	}
	var lc *settings.LocalChat
	if i := a.bindingIndex(pid); i >= 0 {
		lc = a.s.Bindings[i].Chat
		if err == nil {
			// Hold the binding live until the request reaches its seat so a
			// concurrent eviction or GC cannot drop it before SendRequest.
			a.discussWaitingLocked(pid, 1)
			defer a.discussWaiting(pid, -1)
		}
		if o := chatOwner(lc); o != nil && !lc.UntilDone && err == nil {
			// The asking owner is live now: a short-lived subagent is seen
			// before it ends, so its chat retires with it (retire.go).
			a.observeOwnerLocked(pid, *o, a.liveAgentsLocked(), time.Now())
		}
	}
	a.mu.Unlock()
	if errors.Is(err, errUnknownLocalChat) {
		writeCodedError(w, http.StatusNotFound, "not_found")
		return
	}
	if err != nil {
		a.failed(w, "discuss project", err)
		return
	}
	if c == nil {
		writeCodedError(w, http.StatusServiceUnavailable, "not_running")
		return
	}
	chat, err := c.n.NewProjectChat(nil)
	if err != nil {
		a.failed(w, "discuss chat", err)
		return
	}
	// An external interactive session keeps its folder hook in the network
	// project when one exists. The message records the session (its origin):
	// the seat's reply is unread for it alone, and its hooks take it from here
	// also after the direct wait ends (controlUnread). AgentLink-launched
	// seats use their explicit project selector in hooks.
	send := node.SendRequest{ChatID: chat.ID, Body: req.Body, Folder: dir, SessionID: req.SessionID, AgentID: req.AgentID,
		AgentType: req.AgentType, Seat: req.Seat, AuthorKind: authorKind(req)}
	// Serialize the check and addition across concurrent discuss requests of
	// the binding (its node's seats), not the whole app.
	// The seat is never the caller's own, nor one waiting upstream in the
	// caller's chain (DiscussSeat): another seat of the provider is added.
	mu := a.discussLock(pid)
	mu.Lock()
	seat, err := c.n.DiscussSeat(req.Provider, chat.ID, send)
	if err != nil {
		mu.Unlock()
		if several, ok := errors.AsType[*node.SeveralJoinedError](err); ok {
			writeSeveralJoined(w, several.Labels)
			return
		}
		a.failed(w, "discuss agent", err)
		return
	}
	added := false
	if seat == "" {
		// The new seat starts only after the message is queued for it, so its
		// first turn (with the introduction) carries the message.
		view, addErr := c.n.AddSeat(node.SeatRequest{Provider: req.Provider, Defer: true}) //nolint:contextcheck // the seat turn outlives the request and runs under the node's own context
		if addErr != nil {
			mu.Unlock()

			if errors.Is(addErr, node.ErrSeatLimit) {
				// Every seat of the provider is the caller or waits in its chain.
				writeCodedError(w, http.StatusConflict, "discuss_no_seat")
				return
			}
			a.failed(w, "discuss agent", addErr)
			return
		}
		seat, added = view.ID, true
	}
	send.AskSeats = []string{seat}
	message, err := c.n.SendRequest(send)
	if err != nil {
		if added {
			if removeErr := c.n.RemoveSeat(seat); removeErr != nil && !errors.Is(removeErr, node.ErrUnknownSeat) {
				a.log.Warn("discuss: remove the new seat", "seat", seat, "err", removeErr)
			}
		}
		mu.Unlock()
		a.failed(w, "discuss message", err)
		return
	}
	queued := discussQueued(c.n, seat)
	if !queued && message.HoldReason == "" {
		// Before another discuss of the chat picks its seat (mu): the asked seat
		// must not ask this caller back while it waits.
		c.n.ExpectReply(message, wait)
	}
	mu.Unlock()
	posted = true
	if added {
		if _, startErr := c.n.StartSeat(seat, false); startErr != nil { //nolint:contextcheck // the seat turn outlives the request and runs under the node's own context
			a.log.Warn("start discuss seat", "seat", seat, "err", startErr)
		}
	}
	a.changed(pid)
	view := localChatViewOf(lc)
	if lc != nil && lc.Temporary && !lc.UntilDone {
		view.ExpiresAt = time.Now().UTC().Add(TempChatIdle) // counted from this message
	}
	writeJSON(w, struct {
		Project string `json:"project"`
		Chat    string `json:"chat"`
		ID      string `json:"id"`
		Seat    string `json:"seat"`
		Queued  bool   `json:"queued,omitempty"`
		// Scope is the chat's kind (LocalChatView.Scope); Topic and ExpiresAt
		// as in LocalChatView.
		Scope     string    `json:"scope"`
		Topic     string    `json:"topic,omitempty"`
		ExpiresAt time.Time `json:"expires_at,omitzero"`
		// HoldReason: no seat answers it automatically (node.HoldAutoLimit):
		// the caller returns at once instead of waiting for a reply.
		HoldReason string `json:"hold_reason,omitempty"`
		// Held and Note say the same in words (node.HoldNote), for a caller
		// that words nothing itself (Claude Code's in-process module).
		Held bool   `json:"held,omitempty"`
		Note string `json:"note,omitempty"`
	}{pid, chat.ID, message.ID, seat, queued, view.Scope, view.Topic, view.ExpiresAt, message.HoldReason,
		message.HoldReason != "", joinNotes(cmp.Or(holdNote(message.HoldReason), c.n.SeatUnreachable(seat)), c.n.LanguageNote(message))})
}

// writeSeveralJoined refuses a discuss with an agent that several open sessions
// of the chat are: the caller picks one of labels.
func writeSeveralJoined(w http.ResponseWriter, labels []string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusConflict)
	_ = json.NewEncoder(w).Encode(apiError{Error: msg("error.discuss_several", map[string]string{"labels": strings.Join(labels, ", ")}), Code: "discuss_several"})
}

// joinNotes is the notes that are not empty, as one.
func joinNotes(notes ...string) string {
	return strings.Join(slices.DeleteFunc(notes, func(s string) bool { return s == "" }), "; ")
}

// holdNote is node.HoldNote of a hold reason, "" for none.
func holdNote(reason string) string {
	if reason == "" {
		return ""
	}
	return node.HoldNote(reason)
}

// validAgentRef reports a subagent id of at most 128 printable ASCII
// characters and a type of at most 128 bytes on one line (both may be empty):
// what a chat owner takes (settings.LocalChatOwner).
func validAgentRef(id, typ string) bool {
	return len(id) <= 128 && !strings.ContainsFunc(id, func(r rune) bool { return r < 0x21 || r > 0x7e }) &&
		len(typ) <= 128 && !strings.ContainsAny(typ, "\r\n")
}

// authorKind is a person only for a direct call: no session, no seat, no tool.
func authorKind(req discussRequest) string {
	if req.SessionID == "" && req.Seat == "" && !req.Agent {
		return node.AuthorHuman
	}
	return node.AuthorAgent
}

func (a *App) bindingDirLocked(pid string) string {
	for _, b := range a.s.Bindings {
		if b.ID == pid {
			return b.Dir
		}
	}
	return ""
}

// finishDiscuss persists the caller's decision. gcLocalChats waits for the
// accepted questions, seat turns, readers and unread replies before leaving.
func (a *App) finishDiscuss(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Chat string `json:"chat"`
	}
	if !decode(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Chat) == "" {
		writeCodedError(w, http.StatusBadRequest, "bad_request")
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for i, b := range a.s.Bindings {
		c := a.projects[b.ID]
		if c == nil || !c.n.OwnsChat(req.Chat) {
			continue
		}
		if b.Chat == nil || !b.Chat.UntilDone {
			writeCodedError(w, http.StatusConflict, "discuss_not_explicit")
			return
		}
		info, err := c.n.Chat(req.Chat)
		if err != nil {
			a.failed(w, "finish discussion", err)
			return
		}
		if info.Closed {
			writeCodedError(w, http.StatusConflict, "chat_closed")
			return
		}
		if !b.Chat.FinishRequested {
			lc := *b.Chat
			lc.FinishRequested = true
			if err := a.saveLocalChatLocked(i, lc); err != nil {
				a.failed(w, "finish discussion", err)
				return
			}
		}
		writeJSON(w, map[string]bool{"finished": true})
		return
	}
	if a.legacy != nil && a.legacy.n.OwnsChat(req.Chat) {
		writeCodedError(w, http.StatusConflict, "discuss_not_explicit")
		return
	}
	writeCodedError(w, http.StatusNotFound, "not_found")
}

// discussReply waits for the asked seat's direct answer to one discuss message.
// A subscription is installed before reading history, so a reply cannot fall
// into a gap between the history check and the next event.
func (a *App) discussReply(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	pid, chat, id, seat := q.Get("project"), q.Get("chat"), q.Get("id"), q.Get("seat")
	// client_ack=1: the caller acknowledges the reply itself once it decoded
	// it (discussMessage). Without it (callers before v0.6.30, whose MCP
	// servers outlive an update) the reply is read here as they expect.
	clientAck := q.Get("client_ack") == "1"
	timeout, err := time.ParseDuration(q.Get("timeout"))
	if pid == "" || chat == "" || id == "" || seat == "" || err != nil || timeout <= 0 || timeout > maxDiscussWait {
		http.Error(w, "invalid discuss reply request", http.StatusBadRequest)
		return
	}
	a.mu.Lock()
	c := a.projects[pid]
	if c != nil {
		a.discussWaitingLocked(pid, 1)
		defer a.discussWaiting(pid, -1)
	}
	a.mu.Unlock()
	if c == nil || !c.n.OwnsChat(chat) {
		http.Error(w, "unknown discuss project or chat", http.StatusNotFound)
		return
	}
	ask, ok, err := discussAsk(c.n, chat, id)
	if err != nil {
		a.failed(w, "discuss history", err)
		return
	}
	if !ok || ask.Kind != "" {
		http.Error(w, "unknown discuss request "+id+" in chat "+chat, http.StatusNotFound)
		return
	}
	if !slices.Contains(ask.AskSeats, seat) {
		http.Error(w, "discuss request "+id+" does not ask seat "+seat+" (asked: "+strings.Join(ask.AskSeats, ", ")+")", http.StatusNotFound)
		return
	}
	// Waiting again for a question an earlier wait gave up on: its reply is
	// delivered as usual from now on (node.ResumeAsk).
	if err := c.n.ResumeAsk(id); err != nil {
		a.failed(w, "discuss resume", err)
		return
	}
	a.changed(pid)
	a.liveChanged()
	if ask.Agent != nil {
		// The asking seat's turn waits here: its turn slot goes to the seats
		// of its chain meanwhile (LendTurn).
		defer c.n.LendTurn(ask.Agent.Seat)()
	}
	// And no one in that chain asks it back meanwhile (DiscussSeat).
	defer c.n.WaitForReply(ask.Message)()
	sub := a.events.subscribe()
	defer sub.close()
	deadline := time.Now().Add(timeout)
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	cursor := ask.Seq
	for {
		// A settings save may restart the project node while this request waits.
		// Read the current node, whose chat history is persisted across restarts.
		a.mu.Lock()
		current, bound := a.projects[pid], a.bindingIndex(pid) >= 0
		a.mu.Unlock()
		if current == nil && bound {
			// The app stops (a quit, an update's relaunch) or its restart
			// failed: the question is kept with the project and its seat
			// answers it once the project runs again, the reply reaching the
			// caller's hooks. Pending, as a queued one: never a failure the
			// caller would ask again for (#38).
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if current == nil {
			http.Error(w, "discuss project was removed", http.StatusGone)
			return
		}
		c = current
		reply, found, scanErr := discussAnswer(c.n, chat, id, seat, &cursor)
		if scanErr != nil {
			a.failed(w, "discuss reply", scanErr)
			return
		}
		if found {
			a.discussReplied(w, c.n, chat, reply, clientAck)
			return
		}
		if discussQueued(c.n, seat) || c.n.AutoHeld(ask.Message) { // held: no turn runs for it
			w.WriteHeader(http.StatusAccepted)
			return
		}
		if st := c.n.SeatAsk(seat, id, deadline); st.Stuck {
			// The seat's turns fail and it does not try again in time: the
			// caller learns why now; the question stays pending for the seat.
			writeDiscussHeld(w, st, c.n.LanguageNote(ask.Message))
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-timer.C:
			// The wait timed out: the asker moves on, so a later reply is
			// pushed to no one (node.AbandonAsk). A reply stored first is
			// handed over instead, atomically against the reply's storing.
			// A cancelled request (above) or a failed one abandons nothing.
			answered, err := c.n.AbandonAsk(chat, id, seat)
			if err != nil {
				a.failed(w, "discuss abandon", err)
				return
			}
			if answered {
				if reply, found, err := discussAnswer(c.n, chat, id, seat, &cursor); err == nil && found {
					a.discussReplied(w, c.n, chat, reply, clientAck)
					return
				} else if err != nil {
					a.failed(w, "discuss reply", err)
					return
				}
			}
			c.n.KeepWaiting(ask.Message)
			w.WriteHeader(http.StatusNoContent)
			return
		case <-sub.wake:
			sub.snapshot()
		}
	}
}

// discussReplied answers the waiting discuss call with reply. A caller that
// acknowledges replies itself gets it unread, so a reply it never decoded
// stays for the session's hooks; a legacy caller has it read here, or its
// hooks would deliver it a second time.
func (a *App) discussReplied(w http.ResponseWriter, n *node.Node, chat string, reply node.ChatMessage, clientAck bool) {
	if !clientAck && reply.Unread {
		if _, err := n.Ack(chat, node.AckRequest{IDs: []string{reply.ID}}); err != nil {
			a.log.Warn("read discuss reply", "id", reply.ID, "err", err)
		}
	}
	writeJSON(w, reply.Message)
}

// writeDiscussHeld answers a discuss wait whose seat cannot answer in time
// (node.SeatAskState): 409 with the hold reason, the seat's error and its next
// try, like a held message (node.HoldSeatFailed). Its error is the caller's
// note, an agent's: note, the question's own one, goes with it.
func writeDiscussHeld(w http.ResponseWriter, st node.SeatAskState, note string) {
	text := "the agent could not answer: " + cmp.Or(st.Error, "no error given")
	if !st.RetryAt.IsZero() {
		text += "; next try " + humantime.Format(st.RetryAt)
	}
	text += "; the question waits for its retry or a person"
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusConflict)
	_ = json.NewEncoder(w).Encode(struct {
		Error      string    `json:"error"`
		Code       string    `json:"code"`
		HoldReason string    `json:"hold_reason"`
		SeatError  string    `json:"seat_error,omitempty"`
		RetryAt    time.Time `json:"retry_at,omitzero"`
	}{joinNotes(text, note), node.HoldSeatFailed, node.HoldSeatFailed, st.Error, st.RetryAt})
}

// discussQueued reports whether seat takes nothing now: paused, or an open
// session out of contact. The question waits for it.
func discussQueued(n *node.Node, seat string) bool {
	if n.Stopped() {
		return true
	}
	for _, s := range n.Seats() {
		if s.ID == seat {
			return s.Stopped || s.Joined && s.Status == node.SeatOffline
		}
	}
	return true // the selected seat was removed while this request was in flight
}

func discussAsk(n *node.Node, chat, id string) (node.ChatMessage, bool, error) {
	var before uint64
	for {
		page, err := n.ChatMessages(chat, before, 0, 1000)
		if err != nil {
			return node.ChatMessage{}, false, err
		}
		for _, m := range page {
			if m.ID == id {
				return m, true, nil
			}
		}
		if len(page) < 1000 || page[0].Seq <= 1 {
			return node.ChatMessage{}, false, nil
		}
		before = page[0].Seq
	}
}

func discussAnswer(n *node.Node, chat, id, seat string, cursor *uint64) (node.ChatMessage, bool, error) {
	for {
		page, err := n.ChatMessages(chat, 0, *cursor, 1000)
		if err != nil {
			return node.ChatMessage{}, false, err
		}
		for _, m := range page {
			*cursor = m.Seq
			if m.Kind == "" && m.ReplyTo == id && m.Agent != nil && m.Agent.Seat == seat {
				return m, true, nil
			}
		}
		if len(page) < 1000 {
			return node.ChatMessage{}, false, nil
		}
	}
}
