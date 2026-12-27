package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/UberMorgott/agent-link/internal/config"
	"github.com/UberMorgott/agent-link/internal/node"
	"github.com/UberMorgott/agent-link/internal/settings"
	"github.com/UberMorgott/agent-link/internal/worker"
)

// The app runs one node per context (docs/plans/projects-v1.md §6): the
// legacy network while a pairing code exists, and one per project binding,
// all on one node.Hub that owns the peer listener and discovery. Every worker
// takes its job slots from one shared worker.Slots.

// appContext is one context on the Hub: its node and, unless it is a project
// without a folder, its worker.
type appContext struct {
	pid    string // project id; "" for the legacy network
	n      *node.Node
	w      *worker.Worker     // nil: a project without a folder, where no agent runs
	cancel context.CancelFunc // stops the worker's Run
	done   chan struct{}      // closed once the worker's Run returned
}

// ErrUnknownProject: no binding (or no legacy network) has that id.
var ErrUnknownProject = errors.New("no such project")

// projectTopic is the event topic of a context: "project:<pid>", the legacy
// network's "project:legacy".
func projectTopic(pid string) string {
	if pid == "" {
		pid = LegacyProjectID
	}
	return "project:" + pid
}

// dataRoot is the legacy context's data directory, next to the settings file.
func (a *App) dataRoot() string { return filepath.Join(filepath.Dir(a.path), "data") }

// projectsRoot holds one data directory per project and .left/.
func (a *App) projectsRoot() string { return filepath.Join(a.dataRoot(), "projects") }

func (a *App) projectDir(pid string) string { return filepath.Join(a.projectsRoot(), pid) }

// bindingIndex is the position of pid in the bindings, or -1.
func (a *App) bindingIndex(pid string) int {
	return slices.IndexFunc(a.s.Bindings, func(b settings.ProjectBinding) bool { return b.ID == pid })
}

// startHubLocked binds the peer listener and starts the Hub and a closed
// slot pool; startNode opens it once every worker has reattached.
func (a *App) startHubLocked(ctx context.Context) error {
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", a.s.BindAddr())
	if err != nil {
		return err
	}
	hctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	hub := node.NewHub(ln, node.HubConfig{Discovery: a.s.DiscoveryOn() && a.Discovery, MaxContexts: settings.MaxBindings, Log: a.log})
	hub.Start(hctx)
	jobs := a.s.MaxJobs
	if jobs <= 0 {
		jobs = worker.DefaultMaxJobs
	}
	a.hub, a.hubCtx, a.hubStop, a.slots = hub, hctx, cancel, worker.NewSlots(jobs)
	a.projects = map[string]*appContext{}
	a.log.Info("hub started", "listen", ln.Addr())
	return nil
}

// workerOptions are the options of a context's worker; hasHandler reports
// whether its agent answers requests (a handler with auto-answer on).
func (a *App) workerOptions(pid string, n *node.Node) (opt worker.Options, hasHandler bool) {
	opt = a.Worker
	opt.MaxJobs = a.s.MaxJobs
	topic := projectTopic(pid)
	opt.OnChange = func() {
		a.events.publish("worker", topic)
		if pid != "" {
			a.liveChanged() // a job in a local chat makes it live
		}
	}
	// Chat requests run in per-chat agent sessions and answer the whole chat.
	opt.Chats, opt.Self = n, a.s.Node
	// Agents reach the app's control API through $AGENTLINK_API, and name
	// their project through $AGENTLINK_PROJECT_ID.
	opt.API, opt.ProjectID, opt.Slots = a.s.APIAddr(), pid, a.slots
	// The handler answers only with auto-answer on, and then only requests no
	// live session takes (node.LiveSession); otherwise messages wait unread.
	cmd, hasHandler := a.s.Command()
	hasHandler = hasHandler && a.s.AutoAnswerOn()
	if hasHandler {
		opt.Agent = a.agentCommand(cmd, a.s.Handler, a.s.ProgramPath(a.s.Handler) != "" && len(a.s.HandlerCommand) == 0)
	}
	return opt, hasHandler
}

// wireWorker makes w the inbound hook of n while it answers requests.
func wireWorker(n *node.Node, w *worker.Worker, hasHandler bool) {
	// Without a handler (or with auto-answer off) no job runs: requests wait
	// unread for a session.
	if hasHandler {
		n.SetInboundHook(w.Accept)
	}
	// Peers show whether this node's worker answers when no session is open.
	n.SetAutoAnswer(hasHandler)
	// A request answered here by hand or by an interactive session stops its job.
	n.SetLocalReplyHook(func(id string) { w.Answered(id) })
}

// newNodeOf opens a context's node with the app's version and change events.
func (a *App) newNodeOf(pid string, cfg config.Config, key []byte) (*node.Node, error) {
	cfg.HistoryDays, cfg.HistoryKeep = settings.HistoryKeepDays, settings.HistoryKeepMessages
	n, err := node.New(cfg, key, a.log)
	if err != nil {
		return nil, err
	}
	n.SetAppVersion(a.Version)
	if a.Waker != nil {
		n.SetSessionWaker(a.Waker)
	}
	if a.Poster != nil {
		n.SetInboxPoster(a.Poster)
	}
	if a.Nudger != nil {
		n.SetTerminalNudger(a.Nudger)
	}
	// Every context's seat turns share one cap (Q3: parallel subagents do not
	// start unbounded agent processes).
	n.SetTurnGate(a.turns)
	n.SetWaits(a.waits)
	n.SetThreadRecord(a.threads)
	n.SetSeated(a.seated)
	n.SetArchiveClaim(a.claimArchive, a.claims.wait)
	if a.Launcher != nil {
		// A new session is of the handler's agent (Claude unless it is Codex);
		// a known last session of the folder is resumed in its own agent.
		n.SetLauncher(a.Launcher, a.s.Handler)
	}
	topic := projectTopic(pid)
	n.SetChangeHook(func(t string) {
		a.events.publish(t, topic)
		if cfg.LocalOnly && (t == "seats" || t == "chats" || t == "messages") {
			a.liveChanged() // a local chat's turns and messages make it live
		}
	})
	// The emergency stop is the app's, for every context (SetStopAll).
	n.SetStopped(a.s.StopAll)
	// So is this member's chat color, which its record carries to the members.
	n.SetChatColor(a.s.ChatColor)
	n.SetDisplay(a.s.Nickname, a.s.NicknameAliases)
	// The event only says something changed: reconcileSession reads the
	// session's current state, so late or reordered events do no harm.
	// A session starting or ending also changes which local chats are live
	// (LocalChatView.Live), whichever project it is in.
	n.SetSessionHook(func(sid string, _ bool) {
		go a.reconcileSession(sid)
		go a.events.publish("projects")
	})
	return n, nil
}

// sessionLock is the lock of session sid's reconciliation (App.sessLocks).
func (a *App) sessionLock(sid string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(sid))
	return &a.sessLocks[h.Sum32()%uint32(len(a.sessLocks))]
}

// discussLock is the lock of who has a seat in the chat of binding pid
// (App.discussLocks): a discuss holds it from the choice of the seat to the
// message, a join or an invite over the whole of its seats, the registration,
// the message and what it takes back, so no other call sees or evicts a seat
// that is not final.
//
// Lock order, first to last: inviteCall.mu, the claim of takeThread, ownerLock,
// discussLock, App.mu, the locks of a node. At most one ownerLock and one
// discussLock at a time (they are shared by hash); retireChat and leaveChat take
// ownerLock then App.mu. Under ownerLock and discussLock nothing waits for an
// agent's process or an answer: turns start in the background, archivals are
// queued. Only takeThread waits, holding inviteCall.mu alone, for which only
// retries of the same call wait.
func (a *App) discussLock(pid string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(pid))
	return &a.discussLocks[h.Sum32()%uint32(len(a.discussLocks))]
}

// ownerLock is the lock of session sid's registration (App.ownerLocks).
func (a *App) ownerLock(sid string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(sid))
	return &a.ownerLocks[h.Sum32()%uint32(len(a.ownerLocks))]
}

// liveSession finds session sid live in any context.
func (a *App) liveSession(ctxs []routeCtx, sid string) (node.Session, bool) {
	for _, c := range ctxs {
		if s, ok := c.n.SessionLive(sid); ok {
			return s, true
		}
	}
	return node.Session{}, false
}

// reconcileSession reconciles the replies of session sid across the
// contexts after it registered, ended or expired: a session registered in
// one (a network project) gets replies in others too (a local seat's reply
// in the folder's local chat, sessionContexts) without being registered
// there. Live in no context, its replies in every context need a person
// (OrphanReplies); live, it holds them everywhere (ReclaimReplies). It runs
// under the session's lock and decides by its current liveness, not by the
// event that started it: every change is followed by a run, and the last
// run sees the last state, whatever order the runs take.
func (a *App) reconcileSession(sid string) {
	mu := a.sessionLock(sid)
	mu.Lock()
	defer mu.Unlock()
	ctxs := a.routeContexts()
	if _, live := a.liveSession(ctxs, sid); live {
		for _, c := range ctxs {
			c.n.ReclaimReplies(sid)
		}
		return
	}
	for _, c := range ctxs {
		c.n.OrphanReplies(sid)
	}
}

// newLegacyContext opens the legacy network's node and worker (not running yet).
func (a *App) newLegacyContext(key []byte) (*appContext, error) {
	cfg := a.s.NodeConfig(a.path, a.s.BindAddr())
	cfg.Discovery = cfg.Discovery && a.Discovery
	n, err := a.newNodeOf("", cfg, key)
	if err != nil {
		return nil, err
	}
	// Sessions bind to areas by folder: a project folder is its area's, the
	// working folder the one of direct messages.
	projects := map[string]string{}
	for area, p := range a.s.Projects {
		projects[area] = p.Dir
	}
	n.SetFolders(a.s.WorkDir, projects)
	// The job store always opens: with no handler, jobs left from an earlier
	// handler fail with a reply, and new requests stay manual.
	opt, hasHandler := a.workerOptions("", n)
	opt.ProjectID = ""
	if hasHandler {
		// Requests addressed to an area with a project run there (see Settings.Projects).
		opt.Project = a.s.Project
	}
	w, err := worker.New(nil, n.SendMessage, cfg.DataDir, a.s.WorkDir, opt, a.log)
	if err != nil {
		return nil, err
	}
	wireWorker(n, w, hasHandler)
	return &appContext{n: n, w: w}, nil
}

// newProjectContext opens the node of project binding b and, when b has a
// folder, its worker there (not running yet). Without a folder the node has
// no folder at all and holds every request that asks it (HoldWithoutFolder).
func (a *App) newProjectContext(b settings.ProjectBinding) (*appContext, error) {
	key, err := config.ProjectKey(b.ID, b.Epoch, b.Secret)
	if err != nil {
		return nil, err
	}
	cfg := config.Config{Node: a.s.Node, Listen: a.s.BindAddr(), API: a.s.APIAddr(), DataDir: a.projectDir(b.ID),
		SecretEnv: "-", Discovery: b.ScopeOf() == settings.ProjectScopeNetwork && a.s.DiscoveryOn() && a.Discovery,
		Project: b.ID, LocalOnly: b.ScopeOf() == settings.ProjectScopeLocal,
		DisableSeats: b.ScopeOf() == settings.ProjectScopeNetwork}
	for _, p := range b.Peers {
		cfg.Peers = append(cfg.Peers, config.Peer{Addr: p})
	}
	n, err := a.newNodeOf(b.ID, cfg, key)
	if err != nil {
		return nil, err
	}
	c := &appContext{pid: b.ID, n: n}
	dir := b.WorkDir()
	if st, err := os.Stat(dir); b.Chat != nil && (err != nil || !st.IsDir()) {
		dir = "" // a local chat's folder is gone: it holds, like a project without one
	}
	n.SetFolders(dir, nil)
	if b.Chat != nil {
		// The app routes here only the chat's own sessions (sessionContexts,
		// registerInChats) or an explicit --project: an asker whose folder is
		// not the chat's still registers and reads its replies (issue #44).
		n.AcceptAnyFolder()
	}
	n.SetStopped(a.s.StopAll || b.StopAgents)
	n.SetAutonomy(autonomyOf(a.effectiveBindingLocked(b)))
	if dir == "" {
		n.SetInboundHook(n.HoldWithoutFolder)
		return c, nil
	}
	n.SetLaunchMode(b.LaunchModeOf())
	opt, hasHandler := a.workerOptions(b.ID, n)
	if c.w, err = worker.New(nil, n.SendMessage, cfg.DataDir, dir, opt, a.log); err != nil {
		return nil, err
	}
	wireWorker(n, c.w, hasHandler)
	return c, nil
}

// reattach registers the context's running jobs with the shared slots.
func (a *App) reattach(c *appContext) {
	if c.w != nil {
		c.w.Reattach(a.hubCtx)
	}
}

// runContextLocked runs c's node on the Hub and its worker.
func (a *App) runContextLocked(c *appContext) error {
	if err := a.hub.Add(c.n); err != nil {
		return err
	}
	if c.w != nil {
		wctx, cancel := context.WithCancel(a.hubCtx)
		c.cancel, c.done = cancel, make(chan struct{})
		go func() {
			defer close(c.done)
			c.w.Run(wctx)
		}()
	}
	if c.pid == "" {
		a.legacy, a.n = c, c.n
	} else {
		a.projects[c.pid] = c
	}
	return nil
}

// startContextLocked opens and runs a context added while the Hub runs: its
// worker reattaches first; the shared slots are open already.
func (a *App) startContextLocked(c *appContext, err error) error {
	if err != nil {
		return err
	}
	a.reattach(c)
	return a.runContextLocked(c)
}

// stopContextLocked stops c's node and worker and waits for them.
func (a *App) stopContextLocked(c *appContext) {
	a.hub.Remove(c.pid)
	if c.cancel != nil {
		c.cancel()
		<-c.done
	}
	if c.pid == "" {
		a.legacy, a.n = nil, nil
	} else {
		delete(a.projects, c.pid)
	}
}

// reportOrphanProjectsLocked logs the data of every project without a
// binding and leaves it where it is: a binding missing from the settings read
// at start (a leave that stopped before moving the data, a file restored or
// edited by hand, or a settings view that is not the real one, as under a
// packaged app's AppData virtualization) must never hide a project's data.
// Putting the binding back brings the project back as it was; joining the
// project again moves the old data to .left first (addProjectLocked).
func (a *App) reportOrphanProjectsLocked() {
	entries, err := os.ReadDir(a.projectsRoot())
	if err != nil {
		return // none yet
	}
	for _, e := range entries {
		if e.IsDir() && config.ValidProjectID(e.Name()) && a.bindingIndex(e.Name()) < 0 {
			a.log.Warn("project data without a binding kept", "project", e.Name(), "dir", a.projectDir(e.Name()), "settings", a.path)
			a.threads.KeepStored(a.projectDir(e.Name()))
		}
	}
}

// moveToLeft moves a project's data directory to .left/<pid>-<unix>, with its
// binding's scope (or leftUnknown) for sweepLeft. No link is followed: linked data
// stays where it is, and so does all when .left is a link.
func (a *App) moveToLeft(pid, scope string) error {
	root, err := os.OpenRoot(a.projectsRoot())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	st, err := root.Lstat(pid)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case !st.IsDir():
		return fmt.Errorf("the data of project %s is a link", pid)
	}
	if err := root.Mkdir(".left", 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if st, err = root.Lstat(".left"); err != nil || !st.IsDir() {
		return cmp.Or(err, errors.New(".left is no folder"))
	}
	marked, err := markLeft(root, pid, scope)
	if err != nil {
		return err // without its note nobody could tell what it was
	}
	name := pid + "-" + strconv.FormatInt(time.Now().Unix(), 10)
	dst := filepath.Join(".left", name)
	for i := 1; ; i++ {
		if _, err := root.Lstat(dst); errors.Is(err, fs.ErrNotExist) {
			break
		} else if err != nil {
			return err
		}
		dst = filepath.Join(".left", fmt.Sprintf("%s-%d", name, i))
	}
	err = root.Rename(pid, dst)
	for i := 0; err != nil && i < 10; i++ { // a scanner may still have the note just written open
		time.Sleep(50 * time.Millisecond)
		err = root.Rename(pid, dst)
	}
	if err != nil {
		if marked {
			err = errors.Join(err, root.Remove(filepath.Join(pid, leftScopeFile)))
		}
		return err
	}
	return nil
}

// LeaveProject leaves project pid (D8): the worker's intake closes unless it
// has unfinished jobs (worker.ErrBusy), the binding is removed from the
// settings, every member is told (a left tombstone), the context stops and
// its data moves to .left. Leaving the legacy network (LegacyProjectID)
// removes its code and secret and keeps its data.
func (a *App) LeaveProject(pid string) error {
	err := a.leaveProject(pid)
	if err == nil {
		a.events.publish("projects", projectTopic(pid), "status", "settings", "participants")
	}
	return err
}

func (a *App) leaveProject(pid string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.leaveProjectLocked(pid)
}

func (a *App) leaveProjectLocked(pid string) error {
	if pid == LegacyProjectID {
		return a.leaveLegacyLocked()
	}
	i := a.bindingIndex(pid)
	if i < 0 {
		return ErrUnknownProject
	}
	c := a.projects[pid]
	if err := quiesce(c); err != nil {
		return err
	}
	dir, scope := a.s.Bindings[i].Dir, a.s.Bindings[i].ScopeOf()
	s := a.s
	s.Bindings = slices.Delete(slices.Clone(s.Bindings), i, i+1)
	if len(s.Bindings) == 0 {
		s.Bindings = nil
	}
	if err := settings.SaveState(a.path, s); err != nil {
		resume(c)
		return err
	}
	a.s = s
	if c != nil {
		if err := c.n.Leave(); err != nil {
			a.log.Warn("leave project", "project", pid, "err", err)
		}
		a.stopContextLocked(c)
	}
	if err := a.moveToLeft(pid, scope); err != nil {
		a.log.Warn("move left project data", "project", pid, "err", err)
	}
	if dir != "" {
		a.syncHooksLocked() // folder hooks follow folders: a local chat has none
	}
	a.reapplyAutonomyLocked() // a local project may follow the changed bindings
	a.log.Info("project left", "project", pid)
	return nil
}

// leaveLegacyLocked drops the legacy network's code and secret and stops it;
// its data stays.
func (a *App) leaveLegacyLocked() error {
	if a.s.Key() == nil {
		return ErrUnknownProject
	}
	c := a.legacy
	if err := quiesce(c); err != nil {
		return err
	}
	s := a.s
	s.Code, s.Secret = "", ""
	if err := settings.SaveState(a.path, s); err != nil {
		resume(c)
		return err
	}
	a.s = s
	if c != nil {
		a.stopContextLocked(c)
	}
	a.log.Info("legacy network left")
	return nil
}

// quiesce closes c's worker intake for a leave or a folder change, or
// reports worker.ErrBusy.
func quiesce(c *appContext) error {
	if c == nil || c.w == nil {
		return nil
	}
	return c.w.Quiesce()
}

// resume reopens the intake quiesce closed, when the change failed.
func resume(c *appContext) {
	if c != nil && c.w != nil {
		c.w.Resume()
	}
}

// setProjectDirLocked binds project pid (or the legacy network's working
// folder) to dir: the worker must have no unfinished jobs (worker.ErrBusy),
// the settings are saved, the context restarts in the new folder and the
// worker's agent sessions of the old folder are dropped, so the next request
// starts a fresh one there. When the context cannot start in the new folder
// everything is put back as it was (the old folder, its sessions, its
// running context). dir must be validated by the caller.
func (a *App) setProjectDirLocked(pid, dir string) error {
	var c *appContext
	old, s := a.s, a.s
	stateDir := a.dataRoot()
	if pid == LegacyProjectID {
		c = a.legacy
		s.WorkDir = dir
	} else {
		i := a.bindingIndex(pid)
		if i < 0 {
			return ErrUnknownProject
		}
		c = a.projects[pid]
		s.Bindings = slices.Clone(s.Bindings)
		s.Bindings[i].Dir = dir
		stateDir = a.projectDir(pid)
	}
	if err := quiesce(c); err != nil {
		return err
	}
	if err := settings.SaveState(a.path, s); err != nil {
		resume(c)
		return err
	}
	a.s = s
	if c != nil {
		a.stopContextLocked(c)
	}
	// The old folder's agent sessions are set aside until the new context runs.
	sessions := filepath.Join(stateDir, "sessions")
	aside := sessions + ".old-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	if err := os.Rename(sessions, aside); err != nil && !errors.Is(err, os.ErrNotExist) {
		a.log.Warn("set aside agent sessions of the old folder", "dir", sessions, "err", err)
	}
	err := a.startContextOfLocked(pid)
	if err != nil {
		a.log.Warn("project did not start in its new folder; the old one is kept", "project", pid, "dir", dir, "err", err)
		a.s = old
		if serr := settings.SaveState(a.path, old); serr != nil {
			a.log.Error("restore the old folder", "project", pid, "err", serr)
		}
		_ = os.RemoveAll(sessions)
		if rerr := os.Rename(aside, sessions); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			a.log.Warn("restore agent sessions of the old folder", "dir", sessions, "err", rerr)
		}
		if rerr := a.startContextOfLocked(pid); rerr != nil {
			a.log.Error("restart project in its old folder", "project", pid, "err", rerr)
		}
		return err
	}
	if err := os.RemoveAll(aside); err != nil {
		a.log.Warn("remove agent sessions of the old folder", "dir", aside, "err", err)
	}
	a.syncHooksLocked()
	a.reapplyAutonomyLocked() // a local project may follow the changed bindings
	return nil
}

// startContextOfLocked starts the context of project pid (or the legacy
// network) as the settings bind it now; nothing while the Hub is down.
func (a *App) startContextOfLocked(pid string) error {
	switch {
	case a.hub == nil:
		return nil
	case pid == LegacyProjectID:
		if key := a.s.Key(); key != nil {
			return a.startContextLocked(a.newLegacyContext(key))
		}
		return nil
	}
	i := a.bindingIndex(pid)
	if i < 0 {
		return ErrUnknownProject
	}
	return a.startContextLocked(a.newProjectContext(a.s.Bindings[i]))
}
