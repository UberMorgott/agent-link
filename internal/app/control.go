package app

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/UberMorgott/agent-link/internal/config"
	"github.com/UberMorgott/agent-link/internal/node"
	"github.com/UberMorgott/agent-link/internal/settings"
)

// The loopback control API (agents, the CLI and the folder hooks) serves
// every context (docs/plans/projects-v1.md §6.1). Each request goes to one
// context's node, picked by the selector `project` (query parameter or JSON
// field: a project id or LegacyProjectID), else by the chat or message it
// names (ids are project-scoped), else by its folder (the deepest bound
// project folder that holds it; `cwd`, the caller's working folder, is a
// routing hint only), else the legacy network, else the only project when the
// request names no folder at all. An explicit
// selector never falls back: an unknown one is 404, and the context must hold
// every chat and message the request names (409). A request no context takes
// is 400 naming the known projects. Lists without a selector (chats,
// sessions) cover every context and name each item's project. A session's
// unread and claim by folder also cover the folder's local project, for the
// replies to that session's own messages there (sessionContexts).

// routeCtx is one running context as the router sees it.
type routeCtx struct {
	id      string // project id or LegacyProjectID
	n       *node.Node
	dir     string // bound folder of a project; "" for the legacy network or none
	workDir string // working folder (dir, local chat's folder, or legacy work dir)
	display string // human-readable project name (Alias, else ProjectMeta().Name)
	scope   string // settings.ProjectScopeNetwork or settings.ProjectScopeLocal
	chat    *settings.LocalChat
}

// routeError is a request the router refuses, as a plain-text control API error.
type routeError struct {
	status int
	text   string
}

func (e *routeError) write(w http.ResponseWriter) { http.Error(w, e.text, e.status) }

var (
	errAmbiguousOwner = &routeError{http.StatusConflict, "ambiguous: the id is in more than one project; name the project"}
	errNotInProject   = &routeError{http.StatusConflict, "the chat or message is not in that project"}
	errNeedsFolder    = &routeError{http.StatusConflict, "project_needs_folder: " + node.ErrNeedsFolder.Error()}
	errFolderOutside  = &routeError{http.StatusConflict, "folder_not_in_project: the folder is not inside the project's folder"}
)

// routeContexts lists the running contexts, the legacy network first.
func (a *App) routeContexts() []routeCtx {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []routeCtx
	if a.legacy != nil {
		out = append(out, routeCtx{id: LegacyProjectID, n: a.legacy.n, workDir: a.s.WorkDir, display: legacyName})
	}
	for _, b := range a.s.Bindings {
		if c := a.projects[b.ID]; c != nil {
			out = append(out, routeCtx{
				id:      b.ID,
				n:       c.n,
				dir:     b.Dir,
				workDir: b.WorkDir(),
				display: cmp.Or(b.Alias, c.n.ProjectMeta().Name),
				scope:   b.ScopeOf(),
				chat:    b.Chat,
			})
		}
	}
	return out
}

// selector is what a control API request names to pick its context.
type selector struct {
	project string
	chat    string   // chat id: its owner
	ids     []string // message ids in rule order (reply_to, then parent): their owner
	folder  string
	cwd     string // the caller's working folder: picks a project, filters nothing
}

const maxNoContextKnown = 8

// noContext is the error of a request no context takes: it names the
// selector that would, with the known projects sorted nearest to folder first.
func noContext(ctxs []routeCtx, folder string) *routeError {
	cand := make([]routeCtx, 0, len(ctxs))
	for _, c := range ctxs {
		if c.chat == nil {
			cand = append(cand, c)
		}
	}
	if len(cand) == 0 {
		cand = slices.Clone(ctxs)
	}
	if len(cand) == 0 {
		return &routeError{http.StatusBadRequest, "folder is not in a project: no project is joined yet"}
	}
	fParts := pathParts(folder)
	slices.SortFunc(cand, func(x, y routeCtx) int {
		dx, dy := commonPathDepth(fParts, pathParts(x.workDir)), commonPathDepth(fParts, pathParts(y.workDir))
		return cmp.Or(cmp.Compare(dy, dx), strings.Compare(x.display, y.display), strings.Compare(x.id, y.id))
	})
	more := 0
	if len(cand) > maxNoContextKnown {
		more = len(cand) - maxNoContextKnown
		cand = cand[:maxNoContextKnown]
	}
	entries := make([]string, 0, len(cand))
	for _, c := range cand {
		entries = append(entries, formatNoContextEntry(c))
	}
	hint := "pass project <id>; known: " + strings.Join(entries, ", ")
	if more > 0 {
		hint += fmt.Sprintf("; +%d more (use projects)", more)
	}
	return &routeError{http.StatusBadRequest, "folder is not in a project: " + hint}
}

func formatNoContextEntry(c routeCtx) string {
	switch {
	case c.display != "" && c.workDir != "":
		return fmt.Sprintf("%s (%s, %s)", c.display, c.id, c.workDir)
	case c.display != "":
		return fmt.Sprintf("%s (%s)", c.display, c.id)
	case c.workDir != "":
		return fmt.Sprintf("%s (%s)", c.id, c.workDir)
	default:
		return c.id
	}
}

func pathParts(p string) []string {
	if p == "" {
		return nil
	}
	clean := filepath.Clean(p)
	vol := filepath.VolumeName(clean)
	rest := strings.Trim(strings.TrimPrefix(clean, vol), string(filepath.Separator))
	var parts []string
	if vol != "" {
		parts = append(parts, vol)
	}
	if rest != "" && rest != "." {
		parts = append(parts, strings.Split(rest, string(filepath.Separator))...)
	}
	return parts
}

func commonPathDepth(a, b []string) int {
	n := min(len(a), len(b))
	for i := range n {
		eq := a[i] == b[i]
		if runtime.GOOS == "windows" {
			eq = strings.EqualFold(a[i], b[i])
		}
		if !eq {
			return i
		}
	}
	return n
}

// route picks the context of sel.
func route(ctxs []routeCtx, sel selector) (routeCtx, *routeError) {
	if sel.project != "" {
		i := slices.IndexFunc(ctxs, func(c routeCtx) bool { return c.id == sel.project })
		if i < 0 {
			return routeCtx{}, &routeError{http.StatusNotFound, "unknown project " + sel.project}
		}
		c := ctxs[i]
		if sel.chat != "" && !c.n.OwnsChat(sel.chat) {
			return routeCtx{}, errNotInProject
		}
		for _, id := range sel.ids {
			if id != "" && !c.n.OwnsMessage(id) {
				return routeCtx{}, errNotInProject
			}
		}
		return c, nil
	}
	if sel.chat != "" {
		if c, ok, err := owner(ctxs, func(n *node.Node) bool { return n.OwnsChat(sel.chat) }); ok || err != nil {
			return c, err
		}
	}
	for _, id := range sel.ids {
		if id == "" {
			continue
		}
		if c, ok, err := owner(ctxs, func(n *node.Node) bool { return n.OwnsMessage(id) }); ok || err != nil {
			return c, err
		}
	}
	for _, folder := range []string{sel.folder, sel.cwd} {
		if folder == "" {
			continue
		}
		best := -1
		for i, c := range ctxs {
			if c.dir != "" && within(c.dir, folder) && (best < 0 || len(filepath.Clean(c.dir)) > len(filepath.Clean(ctxs[best].dir)) ||
				(len(filepath.Clean(c.dir)) == len(filepath.Clean(ctxs[best].dir)) && c.scope != "local" && ctxs[best].scope == "local")) {
				best = i
			}
		}
		if best >= 0 {
			return ctxs[best], nil
		}
	}
	if len(ctxs) > 0 && ctxs[0].id == LegacyProjectID {
		return ctxs[0], nil
	}
	// Without the legacy network a request that names no folder at all is the
	// only project's; a folder outside it is refused rather than guessed.
	if len(ctxs) == 1 && sel.folder == "" && sel.cwd == "" {
		return ctxs[0], nil
	}
	return routeCtx{}, noContext(ctxs, cmp.Or(sel.folder, sel.cwd))
}

// owner is the one context for which has holds; ok is false for none.
func owner(ctxs []routeCtx, has func(*node.Node) bool) (routeCtx, bool, *routeError) {
	var found []routeCtx
	for _, c := range ctxs {
		if has(c.n) {
			found = append(found, c)
		}
	}
	switch len(found) {
	case 0:
		return routeCtx{}, false, nil
	case 1:
		return found[0], true, nil
	}
	return routeCtx{}, false, errAmbiguousOwner
}

// within reports whether path is dir or inside it (case-insensitively on
// Windows, like filepath.Rel).
func within(dir, path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// folderScoped checks a context for the endpoints of agent sessions
// (sessions, wait, unread): a project without a folder has none, and a given
// folder must be inside the project's.
func folderScoped(c routeCtx, folder string) *routeError {
	if c.id == LegacyProjectID {
		return nil
	}
	if c.n.NeedsFolder() {
		return errNeedsFolder
	}
	if folder != "" && !within(c.dir, folder) {
		return errFolderOutside
	}
	return nil
}

// controlAPI serves the control API for every context.
func (a *App) controlAPI() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /discuss", a.discuss)
	mux.HandleFunc("POST /discuss/until-done", a.discuss)
	mux.HandleFunc("POST /discuss/finish", a.finishDiscuss)
	mux.HandleFunc("GET /discuss/reply", a.discussReply)
	mux.HandleFunc("POST /join", a.join)
	mux.HandleFunc("POST /leave", a.leaveChat)
	mux.HandleFunc("POST /invite", a.invite)
	mux.HandleFunc("POST /send", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Project  string   `json:"project"`
			ChatID   string   `json:"chat_id"`
			ReplyTo  string   `json:"reply_to"`
			Parent   string   `json:"parent"`
			Folder   string   `json:"folder"`
			AskSeats []string `json:"ask_seats"`
		}
		if !peekJSON(w, r, &body) {
			return
		}
		sel := selector{project: pick(r, body.Project), chat: body.ChatID, ids: []string{body.ReplyTo, body.Parent}, folder: body.Folder}
		c, err := route(a.routeContexts(), sel)
		if err != nil {
			err.write(w)
			return
		}
		if len(body.AskSeats) > 0 && c.scope != "local" {
			http.Error(w, "ask_seats requires a local project", http.StatusBadRequest)
			return
		}
		unpin, ok := a.pinContext(c.id, c.n)
		if !ok {
			http.Error(w, "unknown project "+c.id, http.StatusNotFound)
			return
		}
		defer unpin()
		c.n.APIHandler().ServeHTTP(w, r)
	})
	mux.HandleFunc("GET /wait", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		a.forward(w, r, selector{project: q.Get("project"), chat: q.Get("chat"), folder: q.Get("folder")}, true)
	})
	mux.HandleFunc("GET /unread", a.controlUnread)
	mux.HandleFunc("POST /sessions", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Project string `json:"project"`
			node.SessionRequest
		}
		if peekJSON(w, r, &body) {
			// Under the session's owner lock: a retirement of its chats (retireChat)
			// sees it back, or removes the seats before it registers.
			mu := a.ownerLock(body.SessionID)
			mu.Lock()
			defer mu.Unlock()
			if body.Provider == node.ProviderAgy {
				a.registerAgy(w, r, body.SessionRequest)
				return
			}
			ctxs := a.routeContexts()
			if len(ctxs) == 0 {
				http.Error(w, notRunning, http.StatusServiceUnavailable)
				return
			}
			sel := selector{project: pick(r, body.Project), folder: body.Folder}
			if sel.project == "" {
				c, rerr := route(ctxs, sel)
				if rerr != nil {
					if chats := sessionChats(ctxs, body.SessionID); len(chats) > 0 {
						registerInChats(w, r, chats)
						return
					}
				} else if joined := joinedContexts(ctxs, body.SessionID); len(joined) > 0 {
					// Beside its folder's context, in every chat it joined.
					if folderScoped(c, sel.folder) == nil {
						joined = append([]routeCtx{c}, slices.DeleteFunc(joined, func(x routeCtx) bool { return x.id == c.id })...)
					}
					registerInChats(w, r, joined)
					return
				}
			}
			a.forward(w, r, sel, true)
		}
	})
	mux.HandleFunc("POST /claim", a.controlClaim)
	mux.HandleFunc("POST /release", a.controlRelease)
	mux.HandleFunc("POST /render", controlRender)
	mux.HandleFunc("GET /sessions", a.controlSessions)
	mux.HandleFunc("DELETE /sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		found := false
		var endErr error
		for _, c := range a.routeContexts() {
			if slices.ContainsFunc(c.n.Sessions(), func(s node.Session) bool { return s.SessionID == id }) {
				found = true
				if err := c.n.EndSession(id); err != nil {
					endErr = errors.Join(endErr, err)
				}
			}
		}
		switch {
		case endErr != nil:
			http.Error(w, endErr.Error(), http.StatusInternalServerError)
		case found:
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, node.ErrUnknownSession.Error()+" "+id, http.StatusNotFound)
		}
	})
	// What a session does now (its hooks' tool kind): every context it is
	// registered in keeps it, in memory only.
	mux.HandleFunc("POST /sessions/{id}/doing", func(w http.ResponseWriter, r *http.Request) {
		var body node.SessionDoingRequest
		if !decode(w, r, &body) {
			return
		}
		id, found := r.PathValue("id"), false
		for _, c := range a.routeContexts() {
			if c.n.SessionDoing(id, body) == nil {
				found = true
			}
		}
		if !found {
			http.Error(w, node.ErrUnknownSession.Error()+" "+id, http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /ack", a.controlAck)
	mux.HandleFunc("POST /reassign", a.controlReassign)
	byChat := func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		ctxs := a.routeContexts()
		if project := r.URL.Query().Get("project"); project == "" &&
			!slices.ContainsFunc(ctxs, func(c routeCtx) bool { return c.n.OwnsChat(id) }) {
			http.Error(w, node.ErrUnknownChat.Error()+" "+id, http.StatusNotFound)
			return
		}
		c, err := route(ctxs, selector{project: r.URL.Query().Get("project"), chat: id})
		if err != nil {
			err.write(w)
			return
		}
		c.n.APIHandler().ServeHTTP(w, r)
	}
	for _, p := range []string{"POST /chats/{id}/ack", "POST /chats/{id}/activity", "GET /chats/{id}", "GET /chats/{id}/messages"} {
		mux.HandleFunc(p, byChat)
	}
	mux.HandleFunc("GET /chats", a.controlChats)
	mux.HandleFunc("GET /seats", a.controlSeats)
	mux.HandleFunc("GET /projects", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, a.Projects()) })
	// Whether Claude Code's in-process module may deliver (asked at a session's
	// start): the app's setting, the same for every context.
	mux.HandleFunc("GET /native", func(w http.ResponseWriter, _ *http.Request) {
		a.mu.Lock()
		set := a.s.NativeClaude
		a.mu.Unlock()
		writeJSON(w, config.NativeView{Claude: config.NativeClaudeOn(set)})
	})
	// The rest names only a project: that context, else the one of the
	// caller's folder, else the legacy network (route).
	byProject := func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		a.forward(w, r, selector{project: q.Get("project"), cwd: q.Get("cwd")}, false)
	}
	for _, p := range []string{"POST /chats", "POST /chats/archive", "POST /session-pin", "DELETE /session-pin", "GET /inbox", "GET /members", "POST /members", "POST /members/remove", "POST /attachments", "GET /attachments/{id}"} {
		mux.HandleFunc(p, byProject)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" { // browsers never reach the control API
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// controlReassign serves POST /reassign: it hands an unread message (in the
// context of the message, or --project) to a session live in any context,
// like a network session that takes its local seat's replies there
// (sessionContexts). Without force only a message that needs a person moves.
func (a *App) controlReassign(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Project string `json:"project"`
		node.ReassignRequest
	}
	if !peekJSON(w, r, &body) {
		return
	}
	ctxs := a.routeContexts()
	c, rerr := route(ctxs, selector{project: pick(r, body.Project), ids: []string{body.ID}})
	if rerr != nil {
		rerr.write(w)
		return
	}
	if !c.n.OwnsMessage(body.ID) {
		http.Error(w, node.ErrUnknownMessage.Error()+" "+body.ID, http.StatusNotFound)
		return
	}
	// Under the target's reconciliation lock: its end or expiry cannot slip
	// between the liveness check and the new route; its reconcileSession runs
	// after and finds the reply waiting for it (needs a person).
	mu := a.sessionLock(body.SessionID)
	mu.Lock()
	target, found := a.liveSession(ctxs, body.SessionID)
	if !found {
		mu.Unlock()
		http.Error(w, node.ErrUnknownSession.Error()+" "+body.SessionID, http.StatusNotFound)
		return
	}
	m, err := c.n.ReassignTo(body.ID, target, body.Force)
	mu.Unlock()
	if err == nil && c.chat != nil {
		// A local chat of other sessions (an agent's own chat): the target's
		// hooks read it from now on (sessionContexts).
		a.mu.Lock()
		if i := a.bindingIndex(c.id); i >= 0 {
			if terr := a.touchLocalChatLocked(i, target.SessionID); terr != nil {
				a.log.Warn("add session to local chat", "project", c.id, "err", terr)
			}
		}
		a.mu.Unlock()
	}
	switch {
	case err == nil:
		writeJSON(w, m)
	case errors.Is(err, node.ErrUnknownMessage):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, node.ErrNotOrphaned):
		http.Error(w, err.Error(), http.StatusConflict)
	default:
		http.Error(w, err.Error(), http.StatusBadRequest)
	}
}

// pick is the selector of the query, else of the JSON body.
func pick(r *http.Request, fromBody string) string {
	return cmp.Or(r.URL.Query().Get("project"), fromBody)
}

// peekJSON decodes the body into v and leaves it readable again for the node.
func peekJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err == nil {
		err = json.Unmarshal(data, v)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return false
	}
	r.Body = io.NopCloser(bytes.NewReader(data))
	return true
}

// forward hands the request to the node of the context sel picks; scoped
// marks the endpoints of agent sessions (folderScoped).
func (a *App) forward(w http.ResponseWriter, r *http.Request, sel selector, scoped bool) {
	c, err := route(a.routeContexts(), sel)
	if err == nil && scoped {
		err = folderScoped(c, sel.folder)
	}
	if err != nil {
		err.write(w)
		return
	}
	c.n.APIHandler().ServeHTTP(w, r)
}

// sessionContexts is the contexts of an agent session's unread and claim: the
// one route picks (folderScoped), then, for a folder and no selector, the
// deepest local project holding the folder when that is another context. A
// session registered in the folder's network project stays there; from the
// local project (its private chat, discuss) it takes only the replies to its
// own messages there (UnreadQuery exact), each claimed and acknowledged in
// its own context (UnreadMessage.Project). Without a selector the local chats
// session used or joined (ownChat) are added the same way; outside
// any project they are all its contexts. exact is the index from which only
// the session's own replies are taken.
func (a *App) sessionContexts(sel selector, session string) (out []routeCtx, exact int, rerr *routeError) {
	ctxs := a.routeContexts()
	var chats []routeCtx
	if sel.project == "" {
		chats = sessionChats(ctxs, session)

	}
	c, err := route(ctxs, sel)
	if err == nil {
		err = folderScoped(c, sel.folder)
		if err == errFolderOutside && ownChat(c, session) {
			// The session's own local chat has no folder: it takes the
			// session's claims from whatever folder it works in.
			err = nil
		}
	}
	if err != nil {
		if len(chats) > 0 && sel.project == "" {
			return chats, 0, nil
		}
		return nil, 0, err
	}
	out = []routeCtx{c}
	if sel.project != "" {
		return out, 1, nil
	}
	best := -1
	for i, x := range ctxs {
		if sel.folder != "" && x.scope == settings.ProjectScopeLocal && x.dir != "" && within(x.dir, sel.folder) &&
			(best < 0 || len(filepath.Clean(x.dir)) > len(filepath.Clean(ctxs[best].dir))) {
			best = i
		}
	}
	if best >= 0 && ctxs[best].id != c.id && folderScoped(ctxs[best], sel.folder) == nil {
		out = append(out, ctxs[best])
	}
	for _, x := range chats {
		if !slices.ContainsFunc(out, func(o routeCtx) bool { return o.id == x.id }) {
			out = append(out, x)
		}
	}
	return out, 1, nil
}

// ownChat reports whether c is a local chat session used
// (settings.LocalChat.Sessions) or joined (node.JoinSeat).
func ownChat(c routeCtx, session string) bool {
	return session != "" && (c.chat != nil && slices.Contains(c.chat.Sessions, session) || c.n.JoinedSeat(session) != "")
}

// sessionChats is the local chats of ctxs session used (ownChat).
func sessionChats(ctxs []routeCtx, session string) []routeCtx {
	var out []routeCtx
	for _, x := range ctxs {
		if ownChat(x, session) {
			out = append(out, x)
		}
	}
	return out
}

// registerInChats serves POST /sessions for a session whose folder is in no
// project: it registers in every local chat it used (sessionChats), its only
// contexts there (sessionContexts). Refused as an unbound folder, its hooks
// delivered nothing and no node woke it, though the replies to its discuss
// waited in those chats. The first chat answers.
func registerInChats(w http.ResponseWriter, r *http.Request, chats []routeCtx) {
	data, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	for _, c := range chats[1:] {
		rr := r.Clone(r.Context())
		rr.Body = io.NopCloser(bytes.NewReader(data))
		c.n.APIHandler().ServeHTTP(discardResponse{}, rr)
	}
	r.Body = io.NopCloser(bytes.NewReader(data))
	chats[0].n.APIHandler().ServeHTTP(w, r)
}

// discardResponse is a ResponseWriter that drops what it is written.
type discardResponse struct{}

func (discardResponse) Header() http.Header         { return http.Header{} }
func (discardResponse) Write(b []byte) (int, error) { return len(b), nil }
func (discardResponse) WriteHeader(int)             {}

// controlUnread serves GET /unread: for a session, the unread messages of every
// context of its folder (sessionContexts), merged in cursor order, each naming
// its project when there are several.
//
// A session the node wakes by pointers takes its messages by this call
// (node.UnreadListing's fetch; it has no cursor: `after` is ignored and the
// answer has no next). Over several contexts each lists only: the
// listings are merged and cut to the one answer, and then exactly the
// messages of that answer are delivered, each in its own context
// (node.Deliver), also in one the session is not registered in (the replies
// to its own messages there). So nothing is read that the answer does not
// show, and nothing it shows is listed again.
func (a *App) controlUnread(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	session := q.Get("session")
	if q.Get("agent") == "1" && session != "" && q.Get("folder") == "" && q.Get("project") == "" {
		// Its own listing that names no folder is of its own folder's
		// messages, whatever directory the call came from (a pointer's CLI
		// command names none).
		// A context it only joined knows the chat's folder, not its own.
		for _, c := range a.routeContexts() {
			folder, ok := c.n.FetchFolder(session)
			if !ok || folder == "" {
				continue
			}
			q.Set("folder", folder)
			if c.n.JoinedSeat(session) == "" {
				break
			}
		}
		r.URL.RawQuery = q.Encode()
	}
	ctxs, from, rerr := a.sessionContexts(selector{project: q.Get("project"), folder: q.Get("folder"), cwd: q.Get("cwd")}, session)
	if rerr != nil {
		rerr.write(w)
		return
	}
	joined := q.Get("joined") == "1" // the chats it joined alone, each message naming its project
	if joined {
		ctxs = joinedContexts(ctxs, session)
		from = len(ctxs)
	}
	if !joined && ((len(ctxs) == 1 && from == 1) || q.Get("session") == "") {
		ctxs[0].n.APIHandler().ServeHTTP(w, r)
		return
	}
	implicitProject := ""
	if folder := q.Get("folder"); folder != "" {
		if def, err := route(a.routeContexts(), selector{folder: folder}); err == nil {
			implicitProject = def.id
		}
	}
	exact := maps.Clone(q)
	exact.Set("exact", "1")
	// Held like one context's (node.WaitUnread) until some context has a message.
	changed := make([]func() <-chan struct{}, 0, len(ctxs))
	for _, c := range ctxs {
		changed = append(changed, c.n.UnreadChanged)
	}
	fetch := false // the session's own listing is its delivery (in a context it is registered in)
	// after: the page of a fetch's listing behind that cursor (node.FetchListing).
	listFrom := func(after *string) (node.UnreadPage, error) {
		out := node.UnreadPage{Messages: []node.UnreadMessage{}}
		more := false
		if after == nil {
			fetch = false
		}
		for i, c := range ctxs {
			query := q
			if i >= from {
				query = exact
			}
			var page node.UnreadPage
			var err error
			if after != nil {
				page, err = c.n.FetchListing(query, *after)
			} else {
				var own bool
				page, own, err = c.n.UnreadListing(query)
				fetch = fetch || own
			}
			if err != nil {
				if i < from {
					return out, err
				}
				continue // the extra context only adds; its failure hides nothing of the first
			}
			for _, m := range page.Messages {
				m.Project = c.id
				m.ProjectImplicit = implicitProject != "" && c.id == implicitProject
				out.Messages = append(out.Messages, m)
			}
			for _, m := range page.Woken {
				m.Project = c.id
				m.ProjectImplicit = implicitProject != "" && c.id == implicitProject
				out.Woken = append(out.Woken, m)
			}
			out.Total += page.Total
			more = more || page.Next != ""
		}
		slices.SortFunc(out.Messages, func(x, y node.UnreadMessage) int { return strings.Compare(x.Cursor, y.Cursor) })
		if q.Get("waiter") != "1" { // a waiter reads only Total
			limit, err := strconv.Atoi(q.Get("limit"))
			if err != nil || limit < 1 {
				limit = 50
			}
			if len(out.Messages) > limit {
				out.Messages, more = out.Messages[:limit], true
			}
			if more && len(out.Messages) > 0 {
				out.Next = out.Messages[len(out.Messages)-1].Cursor
			}
		}
		return out, nil
	}
	list := func() (node.UnreadPage, error) { return listFrom(nil) }
	out, err := node.WaitUnread(r.Context(), q, func() (node.UnreadPage, error) {
		out, err := list()
		if err == nil && fetch && q.Get("after") != "" {
			// A fetch has no cursor (node.FetchFill): every context lists from
			// the start, the ones the session is not registered in too.
			q.Del("after")
			exact.Del("after")
			out, err = list()
		}
		return out, err
	}, changed...)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if fetch {
		into := make([]fetchCtx, 0, len(ctxs))
		for _, c := range ctxs {
			into = append(into, fetchCtx{id: c.id, deliver: c.n.Deliver})
		}
		// A context that failed hides nothing another one acknowledged: the
		// answer is what was delivered, the rest stays unread for the next call.
		// With nothing delivered there is nothing to hide: the call failed, and
		// an empty answer would tell the session that nothing waits for it.
		if a.fetchListed != nil {
			a.fetchListed()
		}
		err := deliverUnread(into, session, &out, node.FetchLimit(q), func(after string) (node.UnreadPage, error) { return listFrom(&after) })
		if fetchFailed(out, err) {
			a.log.Warn("a session's fetch delivered nothing", "session", session, "err", err)
			http.Error(w, "the messages could not be delivered; they stay unread: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if err != nil {
			a.log.Warn("a session's fetch was delivered in part", "session", session, "delivered", len(out.Messages), "err", err)
		}
	}
	writeJSON(w, out)
}

// fetchFailed reports whether a fetch whose delivery ended with err
// (deliverUnread) is an error for its caller: no context delivered anything of
// page. One that delivered a part answers with that part.
func fetchFailed(page node.UnreadPage, err error) bool {
	return err != nil && len(page.Messages) == 0
}

// fetchCtx is one context of a session's fetch: its id (UnreadMessage.Project)
// and its delivery (node.Deliver).
type fetchCtx struct {
	id      string
	deliver func(session string, ids, paused []string) ([]string, error)
}

// deliverUnread makes page, the merged listing of ctxs a session asked for as
// its delivery, that delivery: what one answer carries of it (node.FetchFill:
// at most limit messages; a message its context does not grant is passed over
// and the next listed ones take its room, those of the merged listing's later
// pages too, which next lists), each message delivered in its own context
// (UnreadMessage.Project).
//
// A context whose delivery fails ends nothing: an earlier one acknowledged its
// messages already, and an answer without them would hide what the session can
// never list again. The others are delivered all the same, page is the part
// that was, and the errors are returned for the log. The failed context's
// messages stay unread and the answer says so (node.FetchPartNote): the same
// call made again lists them first (a fetch has no cursor, issue #41) and
// delivers them, or fails (fetchFailed) when that context is all that is left
// and fails still.
func deliverUnread(ctxs []fetchCtx, session string, page *node.UnreadPage, limit int, next func(after string) (node.UnreadPage, error)) error {
	var errs []error
	down := map[string]bool{} // contexts whose delivery failed: not asked again in this call
	first := true
	err := node.FetchFill(page, limit, func(batch []node.UnreadMessage) ([]string, int) {
		var granted []string
		failed := 0 // messages of the batch that were not delivered
		for _, c := range ctxs {
			var ids, paused []string
			for _, m := range batch {
				if m.Project == c.id {
					ids = append(ids, m.ID)
					if m.Paused {
						paused = append(paused, m.ID)
					}
				}
			}
			// The first round with nothing of this context too: the call
			// proves the session takes its wakes there.
			if down[c.id] || (len(ids) == 0 && !first) {
				failed += len(ids)
				continue
			}
			got, err := c.deliver(session, ids, paused)
			if err != nil {
				errs = append(errs, fmt.Errorf("context %s: %w", c.id, err))
				down[c.id] = true
				failed += len(ids)
				continue
			}
			granted = append(granted, got...)
		}
		first = false
		return granted, failed
	}, next)
	if err != nil {
		errs = append(errs, fmt.Errorf("the listing's next page: %w", err))
	}
	return errors.Join(errs...)
}

// controlRelease serves POST /release: every context the session is
// registered in gives back its claims of the ids (node.Release); a context
// that holds none of them changes nothing.
func (a *App) controlRelease(w http.ResponseWriter, r *http.Request) {
	var req node.ReleaseRequest
	if !decode(w, r, &req) {
		return
	}
	for _, c := range a.routeContexts() {
		if err := c.n.Release(req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// controlRender serves POST /render: the text of a delivery (node.Render),
// the same in every context.
func controlRender(w http.ResponseWriter, r *http.Request) {
	var req node.RenderRequest
	if !decode(w, r, &req) {
		return
	}
	res, err := node.Render(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, res)
}

// controlClaim serves POST /claim: with a selector, or when the folder has one
// context, that context grants; else each id is claimed in the context of the
// folder that holds it (the first when none does).
func (a *App) controlClaim(w http.ResponseWriter, r *http.Request) {
	var req struct {
		node.ClaimRequest
		Project string `json:"project"`
	}
	if !peekJSON(w, r, &req) {
		return
	}
	ctxs, _, rerr := a.sessionContexts(selector{project: pick(r, req.Project), folder: req.Folder}, req.SessionID)
	if rerr != nil {
		rerr.write(w)
		return
	}
	if len(ctxs) == 1 {
		ctxs[0].n.APIHandler().ServeHTTP(w, r)
		return
	}
	groups := make([][]string, len(ctxs))
	for _, id := range req.IDs {
		i := max(0, slices.IndexFunc(ctxs, func(c routeCtx) bool { return c.n.OwnsMessage(id) }))
		groups[i] = append(groups[i], id)
	}
	granted := []string{}
	for i, c := range ctxs {
		if len(groups[i]) == 0 {
			continue
		}
		part := req.ClaimRequest
		part.IDs = groups[i]
		got, err := c.n.Claim(part)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		granted = append(granted, got...)
	}
	writeJSON(w, granted)
}

// controlSeats serves GET /seats: with an explicit project, that context;
// else for a folder/cwd it prefers the deepest local project holding it over
// a network project in the same folder, falling back to normal routing.
func (a *App) controlSeats(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	sel := selector{project: q.Get("project"), folder: q.Get("folder"), cwd: q.Get("cwd")}
	ctxs := a.routeContexts()
	if sel.project == "" {
		for _, folder := range []string{sel.folder, sel.cwd} {
			if folder == "" {
				continue
			}
			best, anyMatch := -1, false
			for i, c := range ctxs {
				if c.dir == "" || !within(c.dir, folder) {
					continue
				}
				anyMatch = true
				if c.scope == settings.ProjectScopeLocal &&
					(best < 0 || len(filepath.Clean(c.dir)) > len(filepath.Clean(ctxs[best].dir))) {
					best = i
				}
			}
			if best >= 0 {
				ctxs[best].n.APIHandler().ServeHTTP(w, r)
				return
			}
			if anyMatch {
				break
			}
		}
	}
	c, err := route(ctxs, sel)
	if err != nil {
		err.write(w)
		return
	}
	c.n.APIHandler().ServeHTTP(w, r)
}

// controlChats serves GET /chats: one context's with a selector, else every
// context's, each naming its project, most recent first. With compact=1,
// limit, or cursor it returns a paginated ChatPage (CompactChat when compact=1,
// else ChatInfoView); bare GET /chats keeps returning legacy []ChatInfoView.
func (a *App) controlChats(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	pq, err := node.ParseChatPageQuery(q)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	ctxs := a.routeContexts()
	if project := q.Get("project"); project != "" {
		c, rerr := route(ctxs, selector{project: project})
		if rerr != nil {
			rerr.write(w)
			return
		}
		if !pq.Active {
			c.n.APIHandler().ServeHTTP(w, r)
			return
		}
		ctxs = []routeCtx{c}
	}
	archive, legacy := q.Get("archive") == "1", q.Get("legacy") == "1"
	if pq.Compact {
		out := []node.CompactChat{}
		for _, c := range ctxs {
			chats, err := c.n.Chats(archive, legacy)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			for _, ci := range chats {
				out = append(out, node.CompactChatOf(ci, c.id, c.display, c.workDir))
			}
		}
		writeJSON(w, node.PaginateChats(out, pq, func(c node.CompactChat) (time.Time, string) { return c.LastAt, c.ID }))
		return
	}
	out := []ChatInfoView{}
	for _, c := range ctxs {
		chats, err := c.n.Chats(archive, legacy)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		for _, ci := range chats {
			out = append(out, ChatInfoView{ChatInfo: ci, Project: c.id})
		}
	}
	if pq.Active {
		writeJSON(w, node.PaginateChats(out, pq, func(c ChatInfoView) (time.Time, string) { return c.LastAt, c.ID }))
		return
	}
	slices.SortStableFunc(out, func(x, y ChatInfoView) int { return y.LastAt.Compare(x.LastAt) })
	writeJSON(w, out)
}

// controlSessions serves GET /sessions: every context's live sessions, each
// naming its project.
func (a *App) controlSessions(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, a.allSessions())
}

// allSessions lists every context's live sessions with their project.
func (a *App) allSessions() []SessionView {
	out := []SessionView{}
	for _, c := range a.routeContexts() {
		for _, s := range c.n.Sessions() {
			p, _ := c.n.PinnedSession(s.Area)
			out = append(out, SessionView{Session: s, Project: c.id, Pinned: p.SessionID == s.SessionID})
		}
	}
	return out
}

// controlAck serves POST /ack: with a selector that context acks every id;
// without one each id goes to the context that holds it, and ids none holds
// are not found.
func (a *App) controlAck(w http.ResponseWriter, r *http.Request) {
	var req struct {
		node.AckRequest
		Project string `json:"project"`
	}
	if !peekJSON(w, r, &req) {
		return
	}
	if project := pick(r, req.Project); project != "" {
		a.forward(w, r, selector{project: project}, false)
		return
	}
	if len(req.IDs) == 0 || len(req.IDs) > 1000 {
		http.Error(w, "ids required (at most 1000)", http.StatusBadRequest)
		return
	}
	if len(req.Paused) > 1000 {
		http.Error(w, "at most 1000 paused ids", http.StatusBadRequest)
		return
	}
	ctxs := a.routeContexts()
	groups := map[string][]string{}
	for _, id := range req.IDs {
		c, ok, err := owner(ctxs, func(n *node.Node) bool { return n.OwnsMessage(id) })
		if err != nil {
			err.write(w)
			return
		}
		if ok {
			groups[c.id] = append(groups[c.id], id)
		}
	}
	results := map[string]node.AckResult{}
	for _, c := range ctxs {
		ids := groups[c.id]
		if len(ids) == 0 {
			continue
		}
		var paused []string
		for _, id := range req.Paused {
			if slices.Contains(ids, id) {
				paused = append(paused, id)
			}
		}
		res, err := c.n.Ack("", node.AckRequest{IDs: ids, Paused: paused, SessionID: req.SessionID, AgentID: req.AgentID})
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, node.ErrBadRequest) {
				status = http.StatusBadRequest
			}
			http.Error(w, err.Error(), status)
			return
		}
		for _, x := range res {
			results[x.ID] = x
		}
	}
	out := make([]node.AckResult, 0, len(req.IDs))
	for _, id := range req.IDs {
		x, ok := results[id]
		if !ok {
			x = node.AckResult{ID: id}
		}
		out = append(out, x)
	}
	writeJSON(w, out)
}
