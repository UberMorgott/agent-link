package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/UberMorgott/agent-link/internal/config"
	"github.com/UberMorgott/agent-link/internal/node"
	"github.com/UberMorgott/agent-link/internal/settings"
	"github.com/UberMorgott/agent-link/internal/worker"
)

// The projects web API (docs/plans/projects-v1.md §7.2), under /ui/api/ with
// the page token. Every error is {"error": <sentence>, "code": <code>}.

// legacyName is the legacy network's name in the project list.
const legacyName = "Прежняя сеть"

func (a *App) localProject(pid string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	i := a.bindingIndex(pid)
	return i >= 0 && a.s.Bindings[i].ScopeOf() == settings.ProjectScopeLocal
}

// projectRoutes mounts the projects API on api.
func (a *App) projectRoutes(api *http.ServeMux) {
	const p = "/ui/api/projects"
	api.HandleFunc("GET "+p, func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, a.Projects()) })
	api.HandleFunc("POST "+p, a.createProject)
	api.HandleFunc("POST "+p+"/join", a.joinProject)
	api.HandleFunc("GET "+p+"/{pid}", func(w http.ResponseWriter, r *http.Request) { a.writeView(w, r.PathValue("pid")) })
	api.HandleFunc("POST "+p+"/{pid}/name", a.renameProject)
	api.HandleFunc("POST "+p+"/{pid}/binding", a.bindProject)
	api.HandleFunc("POST "+p+"/{pid}/autonomy/stop", a.stopProjectAgents)
	api.HandleFunc("POST "+p+"/{pid}/invite", a.revealInvite)
	api.HandleFunc("POST "+p+"/{pid}/members/add", a.addProjectMember)
	api.HandleFunc("POST "+p+"/{pid}/members/remove", a.removeProjectMember)
	api.HandleFunc("POST "+p+"/{pid}/leave", a.leave)
	api.HandleFunc("GET "+p+"/{pid}/chats", a.projectChats)
	api.HandleFunc("POST "+p+"/{pid}/chats", a.newProjectChat)
	api.HandleFunc("GET "+p+"/{pid}/chats/{id}", a.projectChat(func(n *node.Node, r *http.Request, id string) (any, error) { return n.Chat(id) }))
	api.HandleFunc("GET "+p+"/{pid}/chats/{id}/messages", a.projectChat(chatMessages))
	api.HandleFunc("POST "+p+"/{pid}/chats/{id}/close", a.projectChat(func(n *node.Node, _ *http.Request, id string) (any, error) {
		return n.CloseChat(id)
	}))
	api.HandleFunc("POST "+p+"/{pid}/chats/{id}/archive", a.projectChat(func(n *node.Node, _ *http.Request, id string) (any, error) {
		return n.ArchiveChat(id)
	}))
	api.HandleFunc("POST "+p+"/{pid}/chats/{id}/members", a.projectChat(chatMembers))
	api.HandleFunc("POST "+p+"/{pid}/send", a.projectSend)
	api.HandleFunc("GET "+p+"/{pid}/seats", a.projectSeats(true, func(n *node.Node, _ *http.Request) (any, error) { return n.Seats(), nil }))
	api.HandleFunc("POST "+p+"/{pid}/seats", a.projectSeats(false, func(n *node.Node, r *http.Request) (any, error) {
		var req node.SeatRequest
		if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, maxBody)).Decode(&req); err != nil {
			return nil, node.ErrBadRequest
		}
		mu := a.discussLock(r.PathValue("pid"))
		mu.Lock()
		defer mu.Unlock()
		return n.AddSeat(req)
	}))
	api.HandleFunc("POST "+p+"/{pid}/seats/{sid}/start", a.projectSeats(false, func(n *node.Node, r *http.Request) (any, error) {
		var req struct {
			Open bool `json:"open"`
		}
		_ = json.NewDecoder(http.MaxBytesReader(nil, r.Body, maxBody)).Decode(&req) // an empty body is fine
		return n.ResumeSeat(r.PathValue("sid"), req.Open)
	}))
	api.HandleFunc("POST "+p+"/{pid}/seats/{sid}/stop", a.projectSeats(true, func(n *node.Node, r *http.Request) (any, error) {
		return n.StopSeat(r.PathValue("sid"))
	}))
	api.HandleFunc("POST "+p+"/{pid}/seats/{sid}/remove", a.projectSeats(true, func(n *node.Node, r *http.Request) (any, error) {
		mu := a.discussLock(r.PathValue("pid"))
		mu.Lock()
		defer mu.Unlock()
		if err := n.RemoveSeat(r.PathValue("sid")); err != nil {
			return nil, err
		}
		return n.Seats(), nil
	}))
}

// projectSeats serves the local agents (seats) of project pid: 404 not_found
// for an unknown project or seat, 400 bad_request for a request the node
// refuses (no folder, a bad provider or label), 409 seats_local_only to add or
// start one in a network project. Seats belong to local chats: a network
// project's agents are the sessions its members open in the project folder;
// there only the calls of anyNetwork (listing, and stopping or removing seats
// left from before) are served.
func (a *App) projectSeats(anyNetwork bool, do func(n *node.Node, r *http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		n, ok := a.contextNode(w, r.PathValue("pid"))
		if !ok {
			return
		}
		if !anyNetwork && !a.localProject(r.PathValue("pid")) {
			writeCodedError(w, http.StatusConflict, "seats_local_only")
			return
		}
		v, err := do(n, r)
		switch {
		case errors.Is(err, node.ErrUnknownSeat):
			writeCodedError(w, http.StatusNotFound, "not_found")
		case errors.Is(err, node.ErrNeedsFolder):
			writeCodedError(w, http.StatusBadRequest, "project_needs_folder")
		case errors.Is(err, node.ErrSeatsDisabled):
			writeCodedError(w, http.StatusConflict, "seats_local_only")
		case err != nil:
			writeCodedError(w, http.StatusBadRequest, "bad_request")
		default:
			writeJSON(w, v)
		}
	}
}

// Projects lists every project by display name, the legacy network last.
func (a *App) Projects() []ProjectView {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := []ProjectView{}
	for _, b := range a.s.Bindings {
		if v, ok := a.projectViewLocked(b.ID); ok {
			out = append(out, v)
		}
	}
	slices.SortStableFunc(out, func(x, y ProjectView) int {
		return cmp.Or(cmp.Compare(strings.ToLower(x.Display), strings.ToLower(y.Display)), cmp.Compare(x.ID, y.ID))
	})
	if v, ok := a.projectViewLocked(LegacyProjectID); ok {
		out = append(out, v)
	}
	return out
}

// projectViewLocked builds the view of pid; ok is false for no such project.
func (a *App) projectViewLocked(pid string) (ProjectView, bool) {
	var v ProjectView
	var c *appContext
	if pid == LegacyProjectID {
		if a.s.Key() == nil {
			return ProjectView{}, false
		}
		c = a.legacy
		v = ProjectView{ID: pid, Legacy: true, Name: legacyName, Dir: a.s.WorkDir, HasInvite: a.s.Code != ""}
	} else {
		i := a.bindingIndex(pid)
		if i < 0 {
			return ProjectView{}, false
		}
		b := a.s.Bindings[i]
		c = a.projects[pid]
		v = ProjectView{ID: pid, Scope: b.ScopeOf(), Alias: b.Alias, Dir: b.Dir, CanRename: true,
			HasInvite: b.ScopeOf() == settings.ProjectScopeNetwork, LaunchMode: b.LaunchModeOf(),
			Autonomy: autonomyViewOf(a.effectiveBindingLocked(b), c)}
		switch {
		case b.Chat != nil:
			v.Chat = a.localChatViewLocked(b)
		case b.ScopeOf() == settings.ProjectScopeLocal:
			v.Activity = a.localActivityLocked(b)
		}
		if c != nil {
			v.Name = c.n.ProjectMeta().Name
		}
	}
	v.Display = cmp.Or(v.Alias, v.Name)
	v.Members = []node.MemberInfo{{Name: a.s.Node, Self: true, Online: true}}
	switch {
	case c != nil:
		v.Members = c.n.Members()
		v.Problem = problemCode(c.n.Problem())
		v.Busy = c.w != nil && c.w.Busy()
	case a.hub != nil:
		// Bound but not running while the others run (it failed to open at
		// start, see the log): it never connects, and a reload cannot help.
		v.Problem = "not_running"
	}
	if i := a.bindingIndex(pid); v.Problem == "" && i >= 0 && v.Scope == settings.ProjectScopeLocal && folderGone(a.s.Bindings[i].WorkDir()) {
		// Its folder was removed: it leaves with the GC once nothing in it
		// waits (gcLocalChats).
		v.Problem = "folder_missing"
	}
	v.Online, v.Total = peerCounts(v.Members)
	v.Agents = agentMachines(v.Members)
	switch {
	case v.Problem != "":
		v.State = ProjectError
	case v.Name == "":
		v.State = ProjectConnecting
	case v.Dir == "" && v.Chat == nil:
		v.State = ProjectNeedsFolder
	default:
		v.State = ProjectReady
	}
	return v, true
}

// peerCounts counts the other members of a member list: this node (Self,
// always online) is left out, so a project whose members are you and one
// online peer reads "online 1 of 1" and its dot goes on only with a peer.
func peerCounts(members []node.MemberInfo) (online, total int) {
	for _, m := range members {
		if m.Self {
			continue
		}
		total++
		if m.Online {
			online++
		}
	}
	return online, total
}

// agentMachines counts the members, this node included, whose machine has an
// open agent session in the project: one member is one machine (one node), so
// two sessions on one computer still count once.
func agentMachines(members []node.MemberInfo) int {
	n := 0
	for _, m := range members {
		if m.Agent && (m.Self || m.Online) {
			n++
		}
	}
	return n
}

// problemCode is the ProjectView problem of a node's last handshake failure;
// timeouts, refused dials and the rest set none.
func problemCode(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, node.ErrAuth):
		return "auth"
	case errors.Is(err, node.ErrUnknownProject):
		return "unknown_project"
	case errors.Is(err, node.ErrWrongProject):
		return "wrong_project"
	case errors.Is(err, node.ErrRemoved):
		return "removed"
	case errors.Is(err, node.ErrNameTaken):
		return "name_taken"
	}
	return ""
}

func (a *App) writeView(w http.ResponseWriter, pid string) {
	a.mu.Lock()
	v, ok := a.projectViewLocked(pid)
	a.mu.Unlock()
	if !ok {
		writeCodedError(w, http.StatusNotFound, "not_found")
		return
	}
	writeJSON(w, v)
}

// changed publishes a change of project pid's binding, meta or membership.
func (a *App) changed(pid string, more ...string) {
	a.events.publish(append([]string{"projects", projectTopic(pid)}, more...)...)
}

// decode reads a JSON body; a bad one answers 400 bad_request.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	if readJSON(w, r, v) != nil {
		writeCodedError(w, http.StatusBadRequest, "bad_request")
		return false
	}
	return true
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) error {
	return json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(v)
}

// failed answers err with its code (errorCode); an error with none is
// logged and answered 500 internal.
func (a *App) failed(w http.ResponseWriter, what string, err error) {
	status, code := a.failure(what, err)
	writeCodedError(w, status, code)
}

// failure is errorCode of err, logged when it has none.
func (a *App) failure(what string, err error) (status int, code string) {
	status, code = errorCode(err)
	if status == http.StatusInternalServerError {
		a.log.Error(what, "err", err)
	}
	return status, code
}

// errorCode is the one map of app and node errors to an API status and code.
func errorCode(err error) (status int, code string) {
	var p *settings.Problem
	switch {
	case errors.As(err, &p) && p.Key == "too_many_projects":
		return http.StatusConflict, p.Key
	case errors.As(err, &p):
		return http.StatusBadRequest, p.Key
	case errors.Is(err, worker.ErrBusy):
		return http.StatusConflict, "project_busy"
	case errors.Is(err, ErrUnknownProject):
		return http.StatusNotFound, "not_found"
	case errors.Is(err, ErrNotConfigured):
		return http.StatusBadRequest, "not_configured"
	case errors.Is(err, ErrNotRunning):
		return http.StatusServiceUnavailable, "not_running"
	case errors.Is(err, node.ErrUnknownChat):
		return http.StatusNotFound, "unknown_chat"
	case errors.Is(err, node.ErrChatClosed):
		return http.StatusConflict, "chat_closed"
	case errors.Is(err, node.ErrLegacyChat):
		return http.StatusConflict, "chat_legacy"
	case errors.Is(err, node.ErrEmptyBody):
		return http.StatusBadRequest, "empty_body"
	case errors.Is(err, node.ErrBadParticipants), errors.Is(err, node.ErrUnknownPeer), errors.Is(err, node.ErrNoChatSupport):
		return http.StatusBadRequest, "chat_participants"
	case errors.Is(err, node.ErrBadRequest), errors.Is(err, node.ErrNotProject):
		return http.StatusBadRequest, "bad_request"
	case errors.Is(err, node.ErrNotChatOwner):
		return http.StatusForbidden, "chat_owner"
	}
	return http.StatusInternalServerError, "internal"
}

// memberError is the code of a member removal's own errors: removing
// oneself, or a member no one knows; ok is false for any other error.
func memberError(err error) (status int, code string, ok bool) {
	switch {
	case errors.Is(err, node.ErrSelf):
		return http.StatusBadRequest, "remove_self", true
	case errors.Is(err, node.ErrUnknownPeer):
		return http.StatusNotFound, "unknown_member", true
	}
	return 0, "", false
}

// checkDir validates a folder to bind ("" = none): an absolute existing
// directory that no other binding than pid's holds.
func (a *App) checkDirLocked(pid, dir, scope string) error {
	if dir == "" {
		return nil
	}
	if st, err := os.Stat(dir); !filepath.IsAbs(dir) || err != nil || !st.IsDir() {
		return &settings.Problem{Key: "dir"}
	}
	for _, b := range a.s.Bindings {
		if b.ID != pid && b.Dir != "" && b.ScopeOf() == scope && settings.DirKey(b.Dir) == settings.DirKey(dir) {
			return &settings.Problem{Key: "dir_taken"}
		}
	}
	return nil
}

// ensureHubLocked starts the Hub when a first context is added later.
func (a *App) ensureHubLocked(ctx context.Context) error {
	if a.hub != nil {
		return nil
	}
	if err := a.startHubLocked(ctx); err != nil {
		return err
	}
	a.slots.Open() // no worker to reattach yet
	return nil
}

// addProjectLocked starts a new project context for b: its data directory
// (and meta, when name is set: the creator's) first, then the settings.
func (a *App) addProjectLocked(ctx context.Context, b settings.ProjectBinding, name string) error {
	s := a.s
	s.Bindings = append(slices.Clone(s.Bindings), b)
	if err := s.ValidateState(); err != nil {
		return err
	}
	if err := a.ensureHubLocked(ctx); err != nil {
		return err
	}
	// Data of an earlier binding of this project (kept at start, see
	// reportOrphanProjectsLocked) goes to .left: a new incarnation never
	// inherits old queues, chats or node id.
	if err := a.moveToLeft(b.ID, leftUnknown); err != nil {
		return err
	}
	// Any failure from here leaves no data directory without a binding.
	started := false
	undo := func(err error) error {
		if started {
			a.stopContextLocked(a.projects[b.ID])
		}
		if lerr := a.moveToLeft(b.ID, b.ScopeOf()); lerr != nil {
			a.log.Warn("move data of a project not added", "project", b.ID, "err", lerr)
		}
		return err
	}
	c, err := a.newProjectContext(b)
	if err != nil {
		return undo(err)
	}
	if name != "" {
		if _, err := c.n.Rename(name); err != nil {
			return undo(err)
		}
	}
	// The context runs before the binding is saved: a binding whose context
	// cannot run (the Hub refuses it) is never kept, since every view of it
	// would stay "connecting" and every call 404 until a restart.
	if err := a.startContextLocked(c, nil); err != nil { //nolint:contextcheck // the context outlives the request: it runs under the Hub's own
		return undo(err)
	}
	started = true
	if err := settings.SaveState(a.path, s); err != nil {
		return undo(err)
	}
	a.s, a.configured = s, true
	if b.Dir != "" {
		a.syncHooksLocked() // folder hooks follow folders: a local chat has none
	}
	a.reapplyAutonomyLocked() // a local project may follow the changed bindings
	return nil
}

func (a *App) createProject(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name  string `json:"name"`
		Dir   string `json:"dir"`
		Alias string `json:"alias"`
	}
	if !decode(w, r, &req) {
		return
	}
	name, err := node.NormalizeProjectName(req.Name)
	if err != nil {
		writeCodedError(w, http.StatusBadRequest, "name")
		return
	}
	alias, dir := strings.TrimSpace(req.Alias), strings.TrimSpace(req.Dir)
	if !settings.ValidAlias(alias) {
		writeCodedError(w, http.StatusBadRequest, "alias")
		return
	}
	pid, err := config.NewProjectID()
	if err != nil {
		a.failed(w, "new project id", err)
		return
	}
	secret, err := config.NewProjectSecret()
	if err != nil {
		a.failed(w, "new project secret", err)
		return
	}
	a.mu.Lock()
	err = a.checkDirLocked("", dir, settings.ProjectScopeNetwork)
	if err == nil {
		if err = settings.CanAddBinding(a.s.Bindings, false); err != nil && a.retireIdleLocalProjectLocked(time.Now()) {
			err = nil
		}
	}
	if err == nil {
		b := settings.ProjectBinding{ID: pid, Epoch: config.ProjectEpoch, Secret: secret, Alias: alias, Dir: filepathClean(dir)}
		err = a.addProjectLocked(r.Context(), b, name)
	}
	v, _ := a.projectViewLocked(pid)
	a.mu.Unlock()
	if err != nil {
		a.failed(w, "create project", err)
		return
	}
	a.changed(pid)
	writeJSON(w, v)
}

func filepathClean(dir string) string {
	if dir == "" {
		return ""
	}
	return filepath.Clean(dir)
}

func (a *App) joinProject(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Invite string `json:"invite"`
		Addr   string `json:"addr"`
		// Dir is the legacy network's working folder, for a code joined while
		// an agent answers (settings.Validate needs one then); an invite
		// ignores it.
		Dir string `json:"dir"`
	}
	if !decode(w, r, &req) {
		return
	}
	addr := strings.TrimSpace(req.Addr)
	if addr != "" {
		norm, err := config.WithDefaultPort(addr)
		if err != nil {
			writeCodedError(w, http.StatusBadRequest, "addr")
			return
		}
		addr = norm
	}
	dir := strings.TrimSpace(req.Dir)
	if dir != "" && !filepath.IsAbs(dir) {
		writeCodedError(w, http.StatusBadRequest, "work_dir")
		return
	}
	invite := strings.TrimSpace(req.Invite)
	if inv, err := config.ParseInvite(invite); err == nil {
		a.joinByInvite(w, r, inv, addr)
		return
	}
	if code, ok := config.NormalizeCode(invite); ok {
		a.joinLegacy(w, r, code, addr, filepathClean(dir))
		return
	}
	writeCodedError(w, http.StatusBadRequest, "invite")
}

// joinByInvite joins project inv. An invite of a project already here opens
// it (created: false) and changes nothing.
func (a *App) joinByInvite(w http.ResponseWriter, r *http.Request, inv config.Invite, addr string) {
	a.mu.Lock()
	var err error
	created := false
	switch i := a.bindingIndex(inv.ProjectID); {
	case i >= 0 && a.s.Bindings[i].Secret != inv.Secret:
		a.mu.Unlock()
		writeCodedError(w, http.StatusConflict, "conflict_secret")
		return
	case i >= 0:
	default:
		if err = settings.CanAddBinding(a.s.Bindings, false); err != nil && !a.retireIdleLocalProjectLocked(time.Now()) {
			break
		}
		b := settings.ProjectBinding{ID: inv.ProjectID, Epoch: inv.Epoch, Secret: inv.Secret}
		if addr != "" {
			b.Peers = []string{addr}
		}
		err, created = a.addProjectLocked(r.Context(), b, ""), true
	}
	v, _ := a.projectViewLocked(inv.ProjectID)
	a.mu.Unlock()
	if err != nil {
		a.failed(w, "join project", err)
		return
	}
	if created {
		a.changed(inv.ProjectID)
	}
	writeJSON(w, JoinResult{Project: v, Created: created})
}

// joinLegacy sets the legacy network's code when none is set and starts it;
// the code already set opens it (created: false).
func (a *App) joinLegacy(w http.ResponseWriter, r *http.Request, code, addr, dir string) {
	a.mu.Lock()
	created, err := false, error(nil)
	switch {
	case a.s.Code == code:
	case a.s.Key() != nil:
		a.mu.Unlock()
		writeCodedError(w, http.StatusConflict, "legacy_exists")
		return
	default:
		created, err = true, a.startLegacyLocked(r.Context(), code, addr, dir)
	}
	v, _ := a.projectViewLocked(LegacyProjectID)
	a.mu.Unlock()
	if err != nil {
		a.failed(w, "join legacy network", err)
		return
	}
	if created {
		a.changed(LegacyProjectID, "status", "settings", "participants")
	}
	writeJSON(w, JoinResult{Project: v, Created: created})
}

func (a *App) startLegacyLocked(ctx context.Context, code, addr, dir string) error {
	s := a.s
	s.Code = code
	if dir != "" {
		s.WorkDir = dir
	}
	if addr != "" {
		s = s.WithPeer(addr)
	}
	if err := settings.SaveState(a.path, s); err != nil {
		return err
	}
	a.s, a.configured = s, true
	a.syncHooksLocked()
	a.reapplyAutonomyLocked() // a local project may follow the changed bindings
	if err := a.ensureHubLocked(ctx); err != nil {
		return err
	}
	return a.startContextLocked(a.newLegacyContext(s.Key())) //nolint:contextcheck // runs under the Hub's context
}

func (a *App) renameProject(w http.ResponseWriter, r *http.Request) {
	pid := r.PathValue("pid")
	var req struct {
		Name string `json:"name"`
	}
	if !decode(w, r, &req) {
		return
	}
	a.mu.Lock()
	_, known := a.projectViewLocked(pid)
	c := a.projects[pid]
	a.mu.Unlock()
	switch {
	case !known:
		writeCodedError(w, http.StatusNotFound, "not_found")
		return
	case pid == LegacyProjectID:
		writeCodedError(w, http.StatusConflict, "legacy_rename")
		return
	}
	name, err := node.NormalizeProjectName(req.Name)
	if err != nil {
		writeCodedError(w, http.StatusBadRequest, "name")
		return
	}
	if c == nil {
		a.failed(w, "rename project", ErrNotRunning)
		return
	}
	if _, err := c.n.Rename(name); err != nil {
		a.failed(w, "rename project", err)
		return
	}
	a.changed(pid)
	a.writeView(w, pid)
}

// bindRequest is the body of POST projects/{pid}/binding (absent: kept; "":
// cleared).
type bindRequest struct {
	Alias      *string `json:"alias"`
	Dir        *string `json:"dir"`
	LaunchMode *string `json:"launch_mode"`
	autonomyRequest
}

// bindProject changes this member's alias, folder, autonomy and launch mode
// of a project. A folder change needs an idle worker (project_busy).
func (a *App) bindProject(w http.ResponseWriter, r *http.Request) {
	pid := r.PathValue("pid")
	var req bindRequest
	if !decode(w, r, &req) {
		return
	}
	a.mu.Lock()
	changed, err := a.bindLocked(pid, req) //nolint:contextcheck // a folder change restarts the context under the Hub's context
	a.mu.Unlock()
	if changed {
		a.changed(pid, "settings", "status")
	}
	if err != nil {
		a.failed(w, "bind project", err)
		return
	}
	a.writeView(w, pid)
}

// bindLocked checks the whole request before it changes anything, then
// applies it: the folder first (it restarts the context and may be refused),
// then the alias, autonomy and launch mode in one save. changed reports that
// something was saved, also when a later step failed.
func (a *App) bindLocked(pid string, req bindRequest) (changed bool, err error) {
	if _, ok := a.projectViewLocked(pid); !ok {
		return false, ErrUnknownProject
	}
	legacy := pid == LegacyProjectID
	if req.Alias != nil {
		*req.Alias = strings.TrimSpace(*req.Alias)
		if !settings.ValidAlias(*req.Alias) || (legacy && *req.Alias != "") {
			return false, &settings.Problem{Key: "alias"}
		}
	}
	if legacy && (!req.empty() || req.LaunchMode != nil) ||
		req.LaunchMode != nil && *req.LaunchMode != node.LaunchDesktop && *req.LaunchMode != node.LaunchTerminal {
		return false, &settings.Problem{Key: "bad_request"}
	}
	old := a.s.WorkDir
	if req.Dir != nil {
		*req.Dir = filepathClean(strings.TrimSpace(*req.Dir))
		scope := settings.ProjectScopeNetwork
		if !legacy {
			b := a.s.Bindings[a.bindingIndex(pid)]
			scope, old = b.ScopeOf(), b.Dir
		}
		if err := a.checkDirLocked(pid, *req.Dir, scope); err != nil {
			return false, err
		}
	}
	if !legacy {
		if _, _, err := a.bindingEditsLocked(pid, req); err != nil {
			return false, err
		}
	}
	if req.Dir != nil && *req.Dir != old {
		if err := a.setProjectDirLocked(pid, *req.Dir); err != nil {
			return false, err
		}
		changed = true
	}
	if legacy {
		return changed, nil
	}
	s, edited, err := a.bindingEditsLocked(pid, req)
	if err != nil || !edited {
		return changed, err
	}
	if err := settings.SaveState(a.path, s); err != nil {
		return changed, err
	}
	a.s = s
	a.reapplyAutonomyLocked() // this project, and the local ones that follow it
	b := s.Bindings[a.bindingIndex(pid)]
	if c := a.projects[pid]; c != nil {
		c.n.SetLaunchMode(b.LaunchModeOf())
	}
	a.log.Info("project binding", "project", pid, "alias", b.Alias, "launch_mode", b.LaunchModeOf(), "autonomy", b.AutonomyOf(),
		"max_auto_depth", b.MaxAutoDepthOf())
	return true, nil
}

// bindingEditsLocked is the settings with req's alias, autonomy and launch
// mode applied to binding pid, validated; edited reports any change.
func (a *App) bindingEditsLocked(pid string, req bindRequest) (s settings.Settings, edited bool, err error) {
	i := a.bindingIndex(pid)
	s = a.s
	s.Bindings = slices.Clone(s.Bindings)
	b := s.Bindings[i]
	if req.Alias != nil && b.Alias != *req.Alias {
		b.Alias, edited = *req.Alias, true
	}
	if !req.empty() {
		b, edited = a.withAutonomyRequestLocked(b, req.autonomyRequest), true
	}
	if req.LaunchMode != nil && b.LaunchModeOf() != *req.LaunchMode {
		b.LaunchMode, edited = *req.LaunchMode, true
	}
	s.Bindings[i] = b
	if edited {
		err = s.ValidateState()
	}
	return s, edited, err
}

// revealInvite answers the invite of a project, the only way its secret
// reaches the page; the legacy network's is its code.
func (a *App) revealInvite(w http.ResponseWriter, r *http.Request) {
	pid := r.PathValue("pid")
	a.mu.Lock()
	_, known := a.projectViewLocked(pid)
	code := a.s.Code
	var b settings.ProjectBinding
	if i := a.bindingIndex(pid); i >= 0 {
		b = a.s.Bindings[i]
	}
	a.mu.Unlock()
	switch {
	case !known:
		writeCodedError(w, http.StatusNotFound, "not_found")
	case pid == LegacyProjectID && code == "":
		writeCodedError(w, http.StatusConflict, "legacy_invite_unavailable")
	case pid == LegacyProjectID:
		writeJSON(w, InviteView{Invite: code})
	case b.ScopeOf() == settings.ProjectScopeLocal:
		writeCodedError(w, http.StatusNotFound, "not_found")
	default:
		writeJSON(w, InviteView{Invite: config.FormatInvite(b.ID, b.Epoch, b.Secret)})
	}
}

// addProjectMember keeps a member's address in the binding (the legacy
// network's peers) and dials it.
func (a *App) addProjectMember(w http.ResponseWriter, r *http.Request) {
	pid := r.PathValue("pid")
	if a.localProject(pid) {
		writeCodedError(w, http.StatusBadRequest, "bad_request")
		return
	}
	var req node.MemberRequest
	if !decode(w, r, &req) {
		return
	}
	addr, err := config.WithDefaultPort(strings.TrimSpace(req.Addr))
	a.mu.Lock()
	_, known := a.projectViewLocked(pid)
	a.mu.Unlock()
	switch {
	case !known:
		writeCodedError(w, http.StatusNotFound, "not_found")
		return
	case err != nil:
		writeCodedError(w, http.StatusBadRequest, "addr")
		return
	case pid == LegacyProjectID:
		err = a.AddMember(addr)
	default:
		err = a.addBindingPeer(pid, addr)
	}
	if err != nil {
		a.failed(w, "add member", err)
		return
	}
	a.writeView(w, pid)
}

func (a *App) addBindingPeer(pid, addr string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	i := a.bindingIndex(pid)
	if i < 0 {
		return ErrUnknownProject
	}
	if !slices.Contains(a.s.Bindings[i].Peers, addr) {
		s := a.s
		s.Bindings = slices.Clone(s.Bindings)
		s.Bindings[i].Peers = append(slices.Clone(s.Bindings[i].Peers), addr)
		if err := settings.SaveState(a.path, s); err != nil {
			return err
		}
		a.s = s
	}
	if c := a.projects[pid]; c != nil {
		return c.n.AddPeer(addr)
	}
	return nil
}

// removeProjectMember removes a member from the project (the tombstone every
// member applies, node.RemoveMember) and drops its addresses from the binding
// (the legacy network's peers): body {"name"}.
func (a *App) removeProjectMember(w http.ResponseWriter, r *http.Request) {
	pid := r.PathValue("pid")
	if a.localProject(pid) {
		writeCodedError(w, http.StatusBadRequest, "bad_request")
		return
	}
	var req node.MemberRequest
	if !decode(w, r, &req) {
		return
	}
	name := strings.TrimSpace(req.Name)
	a.mu.Lock()
	_, known := a.projectViewLocked(pid)
	a.mu.Unlock()
	var err error
	switch {
	case !known:
		writeCodedError(w, http.StatusNotFound, "not_found")
		return
	case name == "":
		writeCodedError(w, http.StatusBadRequest, "bad_request")
		return
	case pid == LegacyProjectID:
		err = a.RemoveMember(name)
	default:
		err = a.removeBindingMember(pid, name)
	}
	if status, code, ok := memberError(err); ok {
		writeCodedError(w, status, code)
		return
	}
	if err != nil {
		a.failed(w, "remove member", err)
		return
	}
	a.changed(pid)
	a.writeView(w, pid)
}

func (a *App) removeBindingMember(pid, name string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	i := a.bindingIndex(pid)
	c := a.projects[pid]
	switch {
	case i < 0:
		return ErrUnknownProject
	case c == nil:
		return ErrNotRunning
	}
	var addrs []string
	for _, m := range c.n.Members() {
		if m.Name == name {
			addrs = m.Addrs
		}
	}
	// The settings are saved first: a failed save leaves the member in place,
	// a failed removal puts the saved settings back.
	peers := slices.DeleteFunc(slices.Clone(a.s.Bindings[i].Peers), func(p string) bool { return slices.Contains(addrs, p) })
	if len(peers) == len(a.s.Bindings[i].Peers) {
		return c.n.RemoveMember(name)
	}
	if len(peers) == 0 {
		peers = nil
	}
	old, s := a.s, a.s
	s.Bindings = slices.Clone(s.Bindings)
	s.Bindings[i].Peers = peers
	if err := settings.SaveState(a.path, s); err != nil {
		return err
	}
	if err := c.n.RemoveMember(name); err != nil {
		if rerr := settings.SaveState(a.path, old); rerr != nil {
			return errors.Join(err, rerr)
		}
		return err
	}
	a.s = s
	return nil
}

func (a *App) leave(w http.ResponseWriter, r *http.Request) {
	if err := a.LeaveProject(r.PathValue("pid")); err != nil {
		a.failed(w, "leave project", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// contextNode is the running node of pid; a missing one answers 404.
func (a *App) contextNode(w http.ResponseWriter, pid string) (*node.Node, bool) {
	a.mu.Lock()
	var c *appContext
	if pid == LegacyProjectID {
		c = a.legacy
	} else {
		c = a.projects[pid]
	}
	a.mu.Unlock()
	if c == nil {
		writeCodedError(w, http.StatusNotFound, "not_found")
		return nil, false
	}
	return c.n, true
}

func (a *App) projectChats(w http.ResponseWriter, r *http.Request) {
	pid := r.PathValue("pid")
	n, ok := a.contextNode(w, pid)
	if !ok {
		return
	}
	chats, err := n.Chats(r.URL.Query().Get("archive") == "1", pid == LegacyProjectID)
	if err != nil {
		a.failed(w, "project chats", err)
		return
	}
	out := make([]ChatInfoView, 0, len(chats))
	for _, c := range chats {
		out = append(out, ChatInfoView{ChatInfo: c, Project: pid})
	}
	writeJSON(w, out)
}

func (a *App) newProjectChat(w http.ResponseWriter, r *http.Request) {
	pid := r.PathValue("pid")
	var req struct {
		Participants []string `json:"participants"`
	}
	if !decode(w, r, &req) {
		return
	}
	n, ok := a.contextNode(w, pid)
	if !ok {
		return
	}
	var info node.ChatInfo
	var err error
	if pid == LegacyProjectID {
		info, err = n.CreateChat(req.Participants, "")
	} else {
		info, err = n.NewProjectChat(req.Participants)
	}
	if err != nil {
		a.failed(w, "chat request", err)
		return
	}
	writeJSON(w, ChatInfoView{ChatInfo: info, Project: pid})
}

// projectChat serves one chat of project pid: 404 unknown_chat for a chat
// that is not the project's.
func (a *App) projectChat(do func(n *node.Node, r *http.Request, id string) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		pid, id := r.PathValue("pid"), r.PathValue("id")
		n, ok := a.contextNode(w, pid)
		if !ok {
			return
		}
		if !n.OwnsChat(id) {
			writeCodedError(w, http.StatusNotFound, "unknown_chat")
			return
		}
		v, err := do(n, r, id)
		if err != nil {
			a.failed(w, "chat request", err)
			return
		}
		if info, ok := v.(node.ChatInfo); ok {
			v = ChatInfoView{ChatInfo: info, Project: pid}
		}
		writeJSON(w, v)
	}
}

func chatMessages(n *node.Node, r *http.Request, id string) (any, error) {
	var nums [3]uint64
	for i, k := range []string{"before", "after", "limit"} {
		if s := r.URL.Query().Get(k); s != "" {
			v, err := strconv.ParseUint(s, 10, 32)
			if err != nil {
				return nil, node.ErrBadRequest
			}
			nums[i] = v
		}
	}
	return n.ChatMessages(id, nums[0], nums[1], int(min(nums[2], 1000)))
}

// chatMembers adds and removes participants of a standalone project chat:
// body {"add": [names], "remove": [names]}.
func chatMembers(n *node.Node, r *http.Request, id string) (any, error) {
	var req struct {
		Add    []string `json:"add"`
		Remove []string `json:"remove"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, maxBody)).Decode(&req); err != nil {
		return nil, node.ErrBadRequest
	}
	return n.SetChatMembers(id, req.Add, req.Remove)
}

// projectSend sends into a chat of project pid, as a person: chat_id is
// required, and it and reply_to must be the project's.
func (a *App) projectSend(w http.ResponseWriter, r *http.Request) {
	pid := r.PathValue("pid")
	var req struct {
		ChatID      string            `json:"chat_id"`
		Body        string            `json:"body"`
		ReplyTo     string            `json:"reply_to"`
		Ask         []string          `json:"ask"`
		AskSeats    []string          `json:"ask_seats"`   // this node's local agents asked (seat ids)
		Attachments []node.Attachment `json:"attachments"` // uploaded: id and name
	}
	if !decode(w, r, &req) {
		return
	}
	if len(req.AskSeats) > 0 && !a.localProject(pid) {
		writeCodedError(w, http.StatusBadRequest, "bad_request")
		return
	}
	n, ok := a.contextNode(w, pid)
	if !ok {
		return
	}
	req.ChatID, req.ReplyTo = strings.TrimSpace(req.ChatID), strings.TrimSpace(req.ReplyTo)
	if req.ChatID == "" || !n.OwnsChat(req.ChatID) || (req.ReplyTo != "" && !n.OwnsMessage(req.ReplyTo)) {
		writeCodedError(w, http.StatusNotFound, "unknown_chat")
		return
	}
	unpin, ok := a.pinContext(pid, n)
	if !ok {
		writeCodedError(w, http.StatusNotFound, "unknown_chat")
		return
	}
	defer unpin()
	m, err := n.SendRequest(node.SendRequest{ChatID: req.ChatID, Body: req.Body, ReplyTo: req.ReplyTo, Ask: req.Ask,
		AuthorKind: node.AuthorHuman, Attachments: req.Attachments, AskSeats: req.AskSeats})
	if err != nil {
		if !attachmentFailed(w, err) {
			a.failed(w, "chat request", err)
		}
		return
	}
	writeJSON(w, m)
}
