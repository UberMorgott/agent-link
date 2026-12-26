package main

// agentlink hook: connects a live interactive Claude Code or Codex session (a
// Gemini one: hook_agy.go) to this node through the agent's own hooks. Nobody can type into a session on
// another machine, but its hooks run this command:
//
//   - SessionStart registers the session (POST /sessions) for its folder, every
//     event is a heartbeat, SessionEnd ends it (DELETE /sessions/{id}).
//   - SessionStart, UserPromptSubmit, PostToolUse and Stop hand the model the
//     node's unread messages for the session's folder (GET /unread) and then
//     acknowledge them (POST /ack), so each is delivered once. Stop blocks
//     only when there is something new.
//   - The person at the session sees a short line (systemMessage).
//   - While the session works on a batch it read, or after it wrote in a chat
//     (agentlink send, noteSent), PreToolUse, UserPromptSubmit and Stop report
//     what it does to those chats (POST /chats/{id}/activity), one line per
//     session.
//   - PreToolUse and PostToolUse tell the node what the main agent does now,
//     a tool kind only (POST /sessions/{id}/doing, on a change: tellDoing).
//   - Both clients tell the node when the session is idle (a Stop that lets
//     it stop) and busy again. The node wakes an idle Claude Code session
//     through its cross-session inbox (the hooks hand it
//     CLAUDE_CODE_MESSAGING_SOCKET and _TOKEN; node/inbox.go) and an idle Codex
//     session with `codex queue` (node.WakeQueue; without a usable codex it
//     hears of messages at its next event).
//   - Claude Code also runs `agentlink hook claude --wait` in the background
//     (asyncRewake): the fallback that wakes an idle session while the node
//     holds no usable inbox of it; see hook_wait.go.
//
// A hook never breaks or stalls its session: every failure (node down, bad
// input) ends quietly with exit 0.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/UberMorgott/agent-link/internal/agenthook"
	"github.com/UberMorgott/agent-link/internal/config"
	"github.com/UberMorgott/agent-link/internal/fileutil"
	"github.com/UberMorgott/agent-link/internal/node"
)

// Hook clients.
const (
	hookClaude = agenthook.Claude
	hookCodex  = agenthook.Codex
	hookAgy    = agenthook.Agy // Gemini (hook_agy.go)
)

// Hook events this command answers; others are ignored.
const (
	evSessionStart  = agenthook.SessionStart
	evPrompt        = agenthook.Prompt
	evPreTool       = agenthook.PreTool
	evPostTool      = agenthook.PostTool
	evStop          = agenthook.Stop
	evSessionEnd    = agenthook.SessionEnd
	evSubagentStart = agenthook.SubagentStart
	evSubagentStop  = agenthook.SubagentStop
	evPostToolFail  = agenthook.PostToolFailure
)

// Limits and timings of the hook.
const (
	hookPageSize    = 50 // unread messages fetched per event
	hookHTTPTimeout = 1500 * time.Millisecond
	hookStateTTL    = 14 * 24 * time.Hour // state files older than this are removed
	// hookHeartbeat: a session re-registers at an event at most this often.
	hookHeartbeat = time.Minute
	// hookMaxStopBlocks: consecutive Stop continuations (stop_hook_active)
	// before Stop lets the session end and leaves the rest for later.
	hookMaxStopBlocks = 3
	// Session TTLs asked of the node. Claude's background waiter heartbeats
	// while the session is idle; Codex has only its events.
	hookTTLClaude = 900
	hookTTLCodex  = 3600
	hookTTLAgy    = 3600
	// hookTTLTerminal: an idle Gemini session in a Herdr terminal. No event
	// keeps it alive, and none is needed: the node checks the terminal before
	// it types there.
	hookTTLTerminal = int(node.MaxSessionTTL / time.Second)
)

// hookInput is the part of the hook's stdin JSON this command reads. Claude
// Code and Codex send the same fields.
type hookInput struct {
	SessionID      string          `json:"session_id"`
	HookEventName  string          `json:"hook_event_name"`
	StopHookActive bool            `json:"stop_hook_active"`
	Prompt         string          `json:"prompt"` // UserPromptSubmit
	Cwd            string          `json:"cwd"`
	ToolName       string          `json:"tool_name"`
	ToolInput      json.RawMessage `json:"tool_input"`
	AgentID        string          `json:"agent_id"`
	AgentType      string          `json:"agent_type"`
	// TranscriptPath is the session's transcript (Claude Code): a wake's
	// marker in it shows the session got that wake (collect).
	TranscriptPath string `json:"transcript_path"`
	// Model is the model's name (Codex: at every event; Claude Code: at
	// SessionStart). Raw: another shape must not fail the whole input.
	Model json.RawMessage `json:"model"`
}

// hookState is what the hooks of one session keep between events.
type hookState struct {
	Folder string `json:"folder,omitempty"`
	// Registered: the last heartbeat the node answered; Unbound: it refused
	// the folder (not the working folder or a project folder).
	Registered time.Time `json:"registered,omitzero"`
	Unbound    bool      `json:"unbound,omitempty"`
	Ended      bool      `json:"ended,omitempty"` // SessionEnd ran: the waiter stops
	// Idle: the node was told the session ended its turn (Codex: the node
	// wakes an idle session, see node.WakeQueue).
	Idle bool `json:"idle,omitempty"`
	// LastEvent is the latest hook event (the waiter wakes only an idle session).
	LastEvent   string    `json:"last_event,omitempty"`
	LastEventAt time.Time `json:"last_event_at,omitzero"`
	// Active: chats this session read a batch of or wrote in this turn, with
	// the message activity is reported for.
	Active map[string]string `json:"active,omitempty"`
	// Subagents keep the chat/request seen at start, even if the parent moves on.
	Subagents map[string]map[string]string `json:"subagents,omitempty"`
	// AgentActivity is each subagent's last activity posted, for coalescing
	// per agent (the main agent's is Activity).
	AgentActivity map[string]agentActivity `json:"agent_activity,omitempty"`
	// Activity is the last activity posted, for coalescing.
	Activity   string    `json:"activity,omitempty"`
	ActivityAt time.Time `json:"activity_at,omitzero"`
	Blocks     int       `json:"blocks,omitempty"` // consecutive Stop blocks
	// Notice: a line for the person, shown at the next event (the waiter
	// cannot show one itself).
	Notice string `json:"notice,omitempty"`
	// Notes for the model at its next event (a request the worker took after
	// the session was told about it).
	Notes []string `json:"notes,omitempty"`
	// Live: the session's live subagents (Claude Code), whose replies only
	// their own hooks deliver; Stamps: ask calls about to run (hook_agents.go).
	Live   map[string]liveAgent `json:"live,omitempty"`
	Stamps []askStamp           `json:"stamps,omitempty"`
	// Doing and DoingSubs: what the node was last told the main agent does
	// and how many subagents it runs (tellDoing); Kids: a Codex session's live
	// subagents (its SubagentStart..SubagentStop), by id.
	Doing     string               `json:"doing,omitempty"`
	DoingSubs int                  `json:"doing_subs,omitempty"`
	Kids      map[string]time.Time `json:"kids,omitempty"`
	// Model is the model the session runs (sessionModel; "" unknown) and
	// ToldModel the one the node was told.
	Model     string `json:"model,omitempty"`
	ToldModel string `json:"told_model,omitempty"`
	// Terminal and TerminalPID: a Gemini session's Herdr terminal and its agy
	// process there (node.SessionRequest).
	Terminal    string `json:"terminal,omitempty"`
	TerminalPID int    `json:"terminal_pid,omitempty"`
	// DownAt: a Gemini session's hook found the app not running (agyDownWait).
	DownAt time.Time `json:"down_at,omitzero"`
}

// hookEnv is where the hook finds the node and keeps its state.
type hookEnv struct {
	api     string // host:port of the node's local API
	dir     string // state directory
	project string // project of an AgentLink-launched local seat, if any
	exe     string // agentlink executable for the SessionStart CLI hint (cliPath)
	now     func() time.Time
}

func (e hookEnv) withProject(q url.Values) url.Values {
	if e.project == "" {
		return q
	}
	if q == nil {
		q = url.Values{}
	}
	q.Set("project", e.project)
	return q
}

func (e hookEnv) clock() time.Time {
	if e.now != nil {
		return e.now()
	}
	return time.Now()
}

// runHook runs `agentlink hook ...`. A hook never breaks the session it runs
// in: every failure (no node, bad input) ends with exit 0 and no output.
func runHook(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "install" {
		return runHookInstall(args[1:], stdout, stderr)
	}
	if len(args) == 0 || (args[0] != hookClaude && args[0] != hookCodex && args[0] != hookAgy) {
		_, _ = fmt.Fprintln(stderr, "usage: agentlink hook <claude|codex|agy> [--event auto] [--wait] | agentlink hook install <claude|codex|agy> [--scope user|project]")
		return 1
	}
	client := args[0]
	flags := flag.NewFlagSet("hook", flag.ContinueOnError)
	flags.SetOutput(stderr)
	event := flags.String("event", "auto", "hook event; auto: hook_event_name of the input")
	wait := flags.Bool("wait", false, "wait in the background for unread messages and wake the session (Claude Code asyncRewake)")
	if err := flags.Parse(args[1:]); err != nil {
		return 1
	}
	// An agent the worker started for a job already gets its request.
	if os.Getenv(envJobID) != "" {
		return 0
	}
	if client == hookAgy {
		if env, err := defaultHookEnv(); err == nil {
			_ = agyHookRun(stdin, stdout, env)
		}
		return 0
	}
	// A headless run (claude -p, codex exec) has nobody behind it: it must
	// neither take messages nor be kept alive by the waiter.
	if hookHeadless(client) {
		return 0
	}
	env, err := defaultHookEnv()
	if err != nil {
		return 0
	}
	if *wait {
		return hookWait(client, stdin, stderr, env, defaultWaitOpts(client))
	}
	// The output is written before the batch is acknowledged (see accept).
	_ = hookRun(client, *event, stdin, stdout, env)
	return 0
}

// envAttended is set by Claude Code for its hooks: "0" in a headless run
// (-p/--print, any output format, also under Claude Desktop's environment),
// "1" in the interactive CLI and in Claude Desktop's sessions.
const envAttended = "CLAUDE_CODE_SESSION_ATTENDED"

// hookHeadless is headless; tests replace it.
var hookHeadless = headless

// pluginNotice is the SessionStart line about a stale installed plugin
// (agenthook.PluginCheck.Notice); tests replace it.
var pluginNotice = func(client string) string { return agenthook.CheckPlugin(client).Notice() }

// headless reports whether the hook runs in a non-interactive agent run that
// no person is behind: `claude -p` or `codex exec`. Claude Code says so in
// envAttended; without it (older versions, Codex) the agent's command line
// decides.
func headless(client string) bool {
	if client == hookClaude {
		if v, ok := os.LookupEnv(envAttended); ok {
			return v == "0"
		}
	}
	return headlessArgs(client, agentCommandLine(client))
}

// headlessArgs reports whether an agent command line (program first) is a
// headless run: claude with -p/--print, codex with the exec subcommand, agy
// with -p/--print/--prompt or a stream input.
func headlessArgs(client string, args []string) bool {
	if len(args) < 2 {
		return false
	}
	for i, a := range args[1:] {
		switch {
		case a == "--":
			return false
		case client == hookClaude && (a == "-p" || a == "--print"):
			return true
		case client == hookCodex && (a == "exec" || (i == 0 && a == "e")):
			return true
		case client == hookAgy && agyPrintFlag.MatchString(a):
			return true
		}
	}
	return false
}

// defaultHookEnv finds the node API like the other client commands and keeps
// state in %APPDATA%\agentlink\hooks.
func defaultHookEnv() (hookEnv, error) {
	cfg, err := loadConfig("hook", "")
	if err != nil {
		return hookEnv{}, err
	}
	dir, err := hookStateDir()
	if err != nil {
		return hookEnv{}, err
	}
	return hookEnv{api: cfg.API, dir: dir, project: strings.TrimSpace(os.Getenv(envProjectID)), exe: cliPath(filepath.Dir(dir))}, nil
}

// hookRun handles one hook event: it reads the input, keeps the session
// registered, delivers unread messages, reports activity and writes the
// event's JSON output to stdout (nothing when there is nothing to say; Codex's
// Stop always gets a JSON object).
func hookRun(client, event string, stdin io.Reader, stdout io.Writer, env hookEnv) error {
	var in hookInput
	if err := json.NewDecoder(io.LimitReader(stdin, 1<<20)).Decode(&in); err != nil {
		return err
	}
	if event == "" || event == "auto" {
		event = in.HookEventName
	}
	if !slices.Contains(agenthook.EventsFor(client), event) || in.SessionID == "" {
		return nil
	}
	quiet := func() {
		if client == hookCodex && (event == evStop || event == evSubagentStop) {
			_, _ = io.WriteString(stdout, "{}\n") // Codex wants JSON from a Stop hook that exits 0
		}
	}
	folder := hookFolder(in.Cwd)
	path := hookStatePath(env.dir, client, in.SessionID)
	if event == evSessionEnd {
		endSession(env, path, in.SessionID)
		return nil
	}
	unlock, err := lockFile(path + ".lock")
	if err != nil {
		quiet()
		return err
	}
	defer unlock()
	if event == evSessionStart {
		pruneHookState(env.dir, env.clock())
	}
	st := loadHookState(path)
	now := env.clock()
	st.LastEvent, st.LastEventAt = event, now
	defer func() { _ = saveHookState(path, st) }()
	// Claude Code names the subagent an event fires in; the node hears the
	// live ones at once (a reply for one is not the session's to wake with).
	agents := client == hookClaude && st.trackAgent(event, in.AgentID, in.AgentType, now)
	if in.AgentID == "" { // a subagent may run another model
		st.Model = cmp.Or(sessionModel(client, in), st.Model)
	}
	// A subagent's event (SubagentStop, or a background subagent's tool call
	// after the parent's turn ended) keeps the parent's idle state: only the
	// main agent's own events begin a turn.
	// The main agent's Stop asks again for a folder refused before: the session
	// may have joined a chat since, and nothing wakes it unregistered.
	recheck := event == evStop && in.AgentID == "" && st.Unbound
	if !heartbeat(env, &st, client, in.SessionID, folder, event == evSessionStart || agents || recheck, (event == evStop || event == evSubagentStop || in.AgentID != "") && st.Idle) {
		quiet()
		return nil
	}
	h := &hookSession{env: env, st: &st, sid: in.SessionID, folder: folder, client: client}
	if client == hookClaude && (event == evPreTool || event == evPostTool || event == evPostToolFail) {
		if key, cmd, ok := askKey(in.ToolName, in.ToolInput); ok {
			if event == evPreTool {
				st.stamp(in.AgentID, in.AgentType, key, cmd, now)
			} else {
				st.dropStamp(in.AgentID, key, cmd)
			}
		}
	}
	if event == evPostToolFail {
		return nil // only the stamp of a failed ask to drop
	}
	if event == evSubagentStop {
		st.dropAgentStamps(in.AgentID)
	}
	if event == evSubagentStart || event == evSubagentStop {
		h.subagent(in.AgentID, in.AgentType, event == evSubagentStop)
		kids := client == hookCodex && st.trackKid(event, in.AgentID, now)
		h.reportCodexAgentState()
		if kids {
			if st.Idle {
				h.tellDoing(node.AgentSubagents) // its turn ended: the node shows it waiting for them
			} else {
				h.tellDoing(cmp.Or(st.Doing, node.AgentThinking))
			}
		}
		quiet()
		return nil
	}
	if in.AgentID != "" && (event == evPreTool || event == evPostTool) {
		// A subagent's tool call: its own line under the session. The chat's
		// messages stay for the main agent; only the replies to what this
		// subagent asked reach it, after its tool calls (Claude Code).
		if event == evPreTool {
			typ, text := toolActivity(folder, in.ToolName, in.ToolInput)
			h.reportAgent(in.AgentID, in.AgentType, typ, text)
		}
		if event == evPostTool && client == hookClaude {
			h.agent = in.AgentID
			if b, err := h.collect(false, false, nil); err == nil && b.text != "" {
				if err := st.say(stdout, b.notice, map[string]any{"hookSpecificOutput": map[string]string{"hookEventName": event, "additionalContext": b.text}}); err != nil {
					return err
				}
				h.accept(b)
				return nil
			}
		}
		return st.say(stdout, "", nil)
	}
	if event == evPreTool {
		h.tellDoing(doingOf(in.ToolName, in.ToolInput))
		typ, text := toolActivity(folder, in.ToolName, in.ToolInput)
		h.reportMain(typ, text, "")
		return st.say(stdout, "", nil)
	}
	if event == evPostTool {
		h.tellDoing(node.AgentThinking) // the tool is done: the model goes on
	}
	b, err := h.collect(event == evStop, event == evStop, func() string { return in.Prompt + "\n" + transcriptTail(in.TranscriptPath) })
	if err != nil {
		quiet()
		return err
	}
	notes := st.Notes
	if event == evStop {
		if b.text == "" {
			h.accept(b) // only woken messages the session got: acknowledged, nothing to add
			b = hookBatch{}
		}
		switch {
		case b.empty():
			st.Blocks = 0
			h.idle()
			heartbeat(env, &st, client, in.SessionID, folder, false, true)
			h.tellKids()
			if st.Notice != "" {
				return st.say(stdout, "", nil)
			}
			quiet()
			return nil
		case in.StopHookActive && st.Blocks >= hookMaxStopBlocks:
			h.idle() // the turn ends all the same: its activity too
			heartbeat(env, &st, client, in.SessionID, folder, false, true)
			h.tellKids()
			quiet() // let it end; the waiter, the node's wake or the next event delivers the rest
			return nil
		}
		if err := st.say(stdout, b.notice, map[string]any{"decision": "block", "reason": withNotes(notes, b.text)}); err != nil {
			return err
		}
		st.Blocks++
		st.Notes = nil
		h.accept(b)
		return nil
	}
	if event == evPrompt {
		h.reportMain("thinking", "думает", "")
	}
	text := withNotes(notes, b.text)
	if event == evSessionStart && env.exe != "" && !hookMCP(client) {
		// agentlink need not be on the agent's own PATH (a plugin's launcher is not):
		// name the executable the CLI commands run.
		text = strings.TrimSpace(text + "\n\n" + cliHint(env.exe))
	}
	notice := b.notice
	if event == evSessionStart {
		// A plugin left at an old install runs hooks this executable may no
		// longer serve: the person hears it once per session, the model never.
		notice = joinNotice(notice, pluginNotice(client))
	}
	if text == "" && notice == "" && st.Notice == "" {
		h.accept(b) // only what the prompt that woke the session carried
		return nil
	}
	var extra map[string]any
	if text != "" {
		extra = map[string]any{"hookSpecificOutput": map[string]string{"hookEventName": event, "additionalContext": text}}
	}
	if err := st.say(stdout, notice, extra); err != nil {
		return err
	}
	st.Notes = nil
	h.accept(b)
	return nil
}

// cliPath is the agentlink executable an agent runs as its CLI: the desktop
// app's marker in dir (exeMarkerName), else this executable.
func cliPath(dir string) string {
	if b, err := os.ReadFile(filepath.Join(dir, exeMarkerName)); err == nil { //nolint:gosec // the marker in agentlink's own settings folder
		if p := strings.TrimSpace(string(b)); p != "" {
			return p
		}
	}
	exe, _ := os.Executable()
	return exe
}

// cliHint is the one SessionStart line naming the CLI's absolute path.
func cliHint(exe string) string { return node.CLIHint(exe) }

// hookFolder is the session's folder: its cwd, absolute and clean.
func hookFolder(cwd string) string {
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	if abs, err := filepath.Abs(cwd); err == nil {
		return abs
	}
	return filepath.Clean(cwd)
}

// heartbeat registers the session (again) when due: at SessionStart, when its
// folder or model changed, when a Codex session became idle or busy (idle), or
// hookHeartbeat after the last time. It reports whether the session is
// registered for a folder of this node; false also when the node is down.
//
// A Codex session asks for node.WakeQueue: the node wakes it when idle
// (`codex queue` in the session's CODEX_HOME), else it reads at its next event.
func heartbeat(env hookEnv, st *hookState, client, sid, folder string, force, idle bool) bool {
	now := env.clock()
	if !force && st.Folder == folder && st.Idle == idle && st.Model == st.ToldModel && now.Sub(st.Registered) < hookHeartbeat {
		return !st.Unbound
	}
	req := sessionRequest(client, sid, folder, idle, liveAgentIDs(*st))
	req.Model, req.Terminal, req.TerminalPID = st.Model, st.Terminal, st.TerminalPID
	if st.Terminal != "" {
		req.TTLSec = hookTTLTerminal
	}
	err := hookCall(env.api, http.MethodPost, "/sessions", env.withProject(nil), req, nil, hookHTTPTimeout)
	var se *apiError
	switch {
	case err == nil:
		if st.Idle != idle || force {
			st.Doing, st.DoingSubs = "", 0 // a turn began or ended: the node forgot what it did
		}
		st.Folder, st.Registered, st.Unbound, st.Ended, st.Idle, st.ToldModel = folder, now, false, false, idle, st.Model
		return true
	case errors.As(err, &se) && se.code == http.StatusBadRequest:
		st.Folder, st.Registered, st.Unbound, st.ToldModel = folder, now, true, st.Model // not a folder of this node
		return false
	default:
		return false // node down: try again at the next event
	}
}

// Claude Code's cross-session inbox of the session, exported to its hooks
// (https://code.claude.com/docs/en/cross-session-messaging.md).
const (
	envInboxSocket = "CLAUDE_CODE_MESSAGING_SOCKET"
	envInboxToken  = "CLAUDE_CODE_MESSAGING_TOKEN"
)

// sessionRequest is the registration of a session of client: Codex asks for
// node.WakeQueue; Claude Code for node.WakeRewake and hands the node its
// inbox (the node wakes it there while idle, else its waiter does). Both
// report whether the session is idle (its turn ended); Claude Code also its
// live subagents (agents).
func sessionRequest(client, sid, folder string, idle bool, agents []string) node.SessionRequest {
	req := node.SessionRequest{SessionID: sid, Provider: client, Folder: folder, Wake: node.WakeRewake, TTLSec: hookTTLClaude, Idle: idle, Agents: agents}
	if client == hookCodex {
		req.Wake, req.TTLSec, req.CodexHome = node.WakeQueue, hookTTLCodex, codexHome()
		return req
	}
	if client == hookAgy {
		req.Wake, req.TTLSec = node.WakeNextEvent, hookTTLAgy
		return req
	}
	sock, tok := strings.TrimSpace(os.Getenv(envInboxSocket)), strings.TrimSpace(os.Getenv(envInboxToken))
	if sock != "" && tok != "" {
		req.InboxSocket, req.InboxToken = sock, tok
	}
	return req
}

// codexHome is the session's CODEX_HOME, absolute, or "" for Codex's default.
func codexHome() string {
	h := strings.TrimSpace(os.Getenv("CODEX_HOME"))
	if h == "" {
		return ""
	}
	if abs, err := filepath.Abs(h); err == nil {
		return abs
	}
	return ""
}

// endSession ends the session's activity, deregisters it and marks its state
// ended, which stops its waiter.
func endSession(env hookEnv, path, sid string) {
	unlock, err := lockFile(path + ".lock")
	if err == nil {
		defer unlock()
	}
	st := loadHookState(path)
	h := &hookSession{env: env, st: &st, sid: sid, folder: st.Folder}
	h.idle()
	st.Ended, st.Active = true, nil
	_ = saveHookState(path, st)
	_ = hookCall(env.api, http.MethodDelete, "/sessions/"+url.PathEscape(sid), env.withProject(nil), nil, nil, hookHTTPTimeout)
}

// writeHookJSON writes the event's JSON output: extra's fields plus
// systemMessage, the line the person at the session sees. Nothing at all when
// both are empty. An error means the agent did not get it whole: nothing it
// carried may be acknowledged.
func writeHookJSON(w io.Writer, notice string, extra map[string]any) error {
	if notice == "" && len(extra) == 0 {
		return nil
	}
	v := map[string]any{}
	maps.Copy(v, extra)
	if notice != "" {
		v["systemMessage"] = notice
	}
	return writeWhole(w, mustJSON(v))
}

// writeWhole writes p to w; a short write is an error.
func writeWhole(w io.Writer, p []byte) error {
	n, err := w.Write(p)
	if err == nil && n < len(p) {
		err = io.ErrShortWrite
	}
	return err
}

// say is writeHookJSON with the notice kept for this event before notice; one
// that did not get out stays for the next event.
func (st *hookState) say(w io.Writer, notice string, extra map[string]any) error {
	if err := writeHookJSON(w, joinNotice(st.Notice, notice), extra); err != nil {
		return err
	}
	st.Notice = ""
	return nil
}

func joinNotice(a, b string) string {
	if a == "" || b == "" {
		return a + b
	}
	return a + "\n" + b
}

func withNotes(notes []string, text string) string { return node.WithNotes(notes, text) }

// hookSession is one hook run of a session, with its state held under lock.
type hookSession struct {
	env    hookEnv
	st     *hookState
	sid    string
	folder string
	client string
	// wakeToken (the waiter's only) makes its claim a wake (node.ClaimRequest).
	wakeToken string
	// waiter: the waiter's run. It asks as the waiter (waiter=1), which the
	// node also gives the requests past the hop limit it wakes nobody for.
	waiter bool
	// agent: a subagent's run (its PostToolUse), which takes only the replies
	// for that subagent (forMe).
	agent string
	// asksOnly takes only the messages that ask this session (a Gemini Stop).
	asksOnly bool
}

// hookBatch is the unread messages one event delivers.
type hookBatch struct {
	text   string   // for the model
	notice string   // for the person
	ids    []string // to acknowledge
	// paused: ids rendered as paused (hop limit), so a release before ack does not consume them.
	paused map[string]bool
	// projects: id -> the project it is acknowledged in (UnreadMessage.Project;
	// none: the context the folder routes to).
	projects map[string]string
	// chats: chat id -> the message of it this session works on (the newest
	// delivered), which its activity is reported for.
	chats map[string]string
}

// add takes m into the batch to acknowledge.
func (b *hookBatch) add(m node.UnreadMessage) {
	b.ids = append(b.ids, m.ID)
	if m.Paused {
		if b.paused == nil {
			b.paused = map[string]bool{}
		}
		b.paused[m.ID] = true
	}
	if m.Project != "" {
		if b.projects == nil {
			b.projects = map[string]string{}
		}
		b.projects[m.ID] = m.Project
	}
}

// byProject groups ids by the project each is in ("" for none), in order.
func byProject[T any](items []T, project func(T) string) ([]string, map[string][]T) {
	var order []string
	groups := map[string][]T{}
	for _, it := range items {
		p := project(it)
		if _, ok := groups[p]; !ok {
			order = append(order, p)
		}
		groups[p] = append(groups[p], it)
	}
	return order, groups
}

// projectQuery is the query naming project, else the hook's own selector.
func (e hookEnv) projectQuery(project string) url.Values {
	if project != "" {
		return url.Values{"project": {project}}
	}
	return e.withProject(nil)
}

func (b hookBatch) empty() bool { return len(b.ids) == 0 }

// collect reads the unread messages of the session's folder that are for this
// session, claims them and formats what fits one hook output. The rest stays
// unread for the next event.
//
// The batch also takes, to acknowledge only, the messages the session was
// woken with (UnreadPage.Woken: by the node's inbox wake or its waiter) that
// proof carries (the prompt, the end of the transcript): the model has them
// already, also when that wake's claim lapsed (then they are listed as
// unread too, and are not delivered again). A nil proof (the waiter's) takes
// none.
func (h *hookSession) collect(stop, actionable bool, proof func() string) (hookBatch, error) {
	var page node.UnreadPage
	q := url.Values{"folder": {h.folder}, "session": {h.sid}, "limit": {fmt.Sprint(hookPageSize)}}
	q = h.env.withProject(q)
	if actionable {
		q.Set("actionable", "1")
	}
	if h.waiter {
		q.Set("waiter", "1")
	}
	if h.client == hookAgy {
		q.Set("joined", "1") // live only where it joined
	}
	h.agentQuery(q)
	if err := hookCall(h.env.api, http.MethodGet, "/unread", q, nil, &page, hookHTTPTimeout); err != nil {
		return hookBatch{}, err
	}
	page = h.forMe(page)
	if h.asksOnly {
		page.Messages = slices.DeleteFunc(page.Messages, func(m node.UnreadMessage) bool { return !m.AsksYou })
		page.Total = len(page.Messages)
	}
	var got []node.UnreadMessage
	if len(page.Woken) > 0 && proof != nil {
		got = provenWoken(page.Woken, proof())
		n := len(page.Messages)
		page.Messages = slices.DeleteFunc(page.Messages, func(m node.UnreadMessage) bool {
			return slices.ContainsFunc(got, func(g node.UnreadMessage) bool { return g.ID == m.ID && g.Project == m.Project })
		})
		page.Total -= n - len(page.Messages)
	}
	page, err := h.claim(page)
	if err != nil {
		return hookBatch{}, err
	}
	b := formatBatch(page, h.folder, h.sid, stop, hookMCP(h.client))
	b.takeWoken(got)
	return b, nil
}

// hookMCP reports whether client provably has the agentlink MCP server loaded:
// Gemini's hooks always pair with it, and Claude Code's bundled plugin ships
// .mcp.json alongside its hooks and exports CLAUDE_PLUGIN_ROOT.
func hookMCP(client string) bool {
	if client == hookAgy {
		return true
	}
	if client == hookClaude {
		if root := strings.TrimSpace(os.Getenv("CLAUDE_PLUGIN_ROOT")); root != "" {
			if _, err := os.Stat(filepath.Join(root, ".mcp.json")); err == nil {
				return true
			}
		}
	}
	return false
}

// provenWoken is the woken messages proof verifiably carries (node.WokenBy:
// that wake's token and the id). None when the agent does not say what the
// prompt was and there is no transcript: they stay the wake's until it
// lapses, and the hooks deliver them then.
func provenWoken(woken []node.UnreadMessage, proof string) []node.UnreadMessage {
	var out []node.UnreadMessage
	for _, m := range woken {
		if node.WokenBy(proof, m) {
			out = append(out, m)
		}
	}
	return out
}

// transcriptTailSize bounds how much of a transcript's end collect reads.
const transcriptTailSize = 4 << 20

// transcriptTail is the end of the session's transcript ("" when there is
// none or it cannot be read): a wake the session got is in it.
func transcriptTail(path string) string { return fileTail(path, transcriptTailSize) }

// fileTail is the last size bytes of the file at path; "" when it cannot be read.
func fileTail(path string, size int64) string {
	if path == "" {
		return ""
	}
	f, err := os.Open(filepath.Clean(path))
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	if info, err := f.Stat(); err == nil && info.Size() > size {
		if _, err := f.Seek(-size, io.SeekEnd); err != nil {
			return ""
		}
	}
	data, _ := io.ReadAll(io.LimitReader(f, size))
	return string(data)
}

// modelTailSize bounds what sessionModel reads of a transcript at each event.
const modelTailSize = 256 << 10

// sessionModel is the model the session runs at event in: what the event
// names, else (Claude Code, which names it at SessionStart alone) the one that
// wrote the main agent's last message in the transcript; "" when neither says.
func sessionModel(client string, in hookInput) string {
	var model string
	if json.Unmarshal(in.Model, &model) == nil && model != "" {
		return model
	}
	if client != hookClaude {
		return ""
	}
	lines := strings.Split(fileTail(in.TranscriptPath, modelTailSize), "\n")
	for _, line := range slices.Backward(lines) {
		if !strings.Contains(line, `"assistant"`) {
			continue
		}
		var e struct {
			Type      string `json:"type"`
			Sidechain bool   `json:"isSidechain"`
			Message   struct {
				Model string `json:"model"`
			} `json:"message"`
		}
		// "<synthetic>": a line Claude Code wrote itself, by no model.
		if json.Unmarshal([]byte(line), &e) == nil && e.Type == "assistant" && !e.Sidechain && e.Message.Model != "" && !strings.HasPrefix(e.Message.Model, "<") {
			return e.Message.Model
		}
	}
	return ""
}

// takeWoken adds to the batch, to acknowledge, the woken messages the session
// is proven to have got (provenWoken).
func (b *hookBatch) takeWoken(got []node.UnreadMessage) {
	for _, m := range got {
		b.add(m)
		if m.ChatID != "" && !m.OwnHuman && !m.Paused && m.Assigned != "worker" {
			b.chats[m.ChatID] = m.ID
		}
	}
}

// claim keeps the messages of page the node grants this session (POST
// /claim): every session of the folder polls the same unread messages, and
// one message goes to one session only, the one it is for (a reply to the
// session's own message) or else the first to claim it. A node without
// /claim (404) grants all, as before.
func (h *hookSession) claim(page node.UnreadPage) (node.UnreadPage, error) {
	if len(page.Messages) == 0 {
		return page, nil
	}
	// Each message is claimed in its own project: the same (project, id,
	// session) goes through claim, wake and ack.
	order, groups := byProject(page.Messages, func(m node.UnreadMessage) string { return m.Project })
	granted := map[string][]string{}
	for _, p := range order {
		req := node.ClaimRequest{SessionID: h.sid, Folder: h.folder, WakeToken: h.wakeToken}
		for _, m := range groups[p] {
			req.IDs = append(req.IDs, m.ID)
		}
		var got []string
		err := hookCall(h.env.api, http.MethodPost, "/claim", h.env.projectQuery(p), req, &got, hookHTTPTimeout)
		var se *apiError
		switch {
		case errors.As(err, &se) && (se.code == http.StatusNotFound || se.code == http.StatusMethodNotAllowed):
			got = req.IDs
		case err != nil:
			return node.UnreadPage{}, err
		}
		granted[p] = got
	}
	out := page
	out.Messages = nil
	for _, m := range page.Messages {
		if slices.Contains(granted[m.Project], m.ID) {
			out.Messages = append(out.Messages, m)
		}
	}
	out.Total -= len(page.Messages) - len(out.Messages)
	return out, nil
}

// accept acknowledges a delivered batch (after it was written out), marks its
// chats as the ones this session works on and tells them it started. A
// request the worker took meanwhile becomes a note for the next event.
func (h *hookSession) accept(b hookBatch) {
	if b.empty() {
		return
	}
	var res []node.AckResult
	order, groups := byProject(b.ids, func(id string) string { return b.projects[id] })
	for _, p := range order {
		var part []node.AckResult
		var q url.Values
		if p != "" {
			q = url.Values{"project": {p}}
		}
		var paused []string
		for _, id := range groups[p] {
			if b.paused[id] {
				paused = append(paused, id)
			}
		}
		req := node.AckRequest{IDs: groups[p], Paused: paused, SessionID: h.sid}
		if err := hookCall(h.env.api, http.MethodPost, "/ack", q, req, &part, hookHTTPTimeout); err != nil {
			continue // still unread: delivered again at the next event
		}
		res = append(res, part...)
	}
	if len(res) == 0 {
		return
	}
	for _, r := range res {
		if r.Assigned != "worker" {
			continue
		}
		for chat, id := range b.chats {
			if id == r.ID {
				delete(b.chats, chat)
				h.st.Notes = append(h.st.Notes, node.WorkerNote(r.ID, chat))
			}
		}
	}
	if len(b.chats) == 0 || h.agent != "" {
		return // a subagent's reply: no activity of the main agent
	}
	if h.st.Active == nil {
		h.st.Active = map[string]string{}
	}
	maps.Copy(h.st.Active, b.chats)
	h.st.Activity = "" // a new batch always shows
	h.reportMain("read", "читает сообщения", "")
}

// formatBatch turns an unread page into the text for the model and the line
// for the person, within node.FormatBudget runes (node.Render; mcp:
// RenderRequest.MCP).
func formatBatch(page node.UnreadPage, folder, sid string, stop, mcp bool) hookBatch {
	b := hookBatch{chats: map[string]string{}}
	mode := node.RenderBatch
	if stop {
		mode = node.RenderStop
	}
	r, err := node.Render(node.RenderRequest{Messages: page.Messages, Total: page.Total, Mode: mode, Folder: folder, SessionID: sid, Kept: true, MCP: mcp})
	if err != nil {
		return b
	}
	for _, m := range r.Shown {
		var um node.UnreadMessage
		um.ID, um.Project, um.Paused = m.ID, m.Project, m.Paused
		b.add(um)
	}
	if r.Chats != nil {
		b.chats = r.Chats
	}
	b.text, b.notice = r.Text, r.Notice
	return b
}

// plural picks the Russian form for n (node.Plural).
func plural(n int, one, few, many string) string { return node.Plural(n, one, few, many) }

// hookCall calls the local API (apiCall) with a short timeout: a hook must
// not stall the session when the node is down.
func hookCall(api, method, path string, q url.Values, body, out any, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return apiCall(ctx, method, apiURL(config.Config{API: api}, path, q), body, out)
}

var sessionJunk = regexp.MustCompile(`[^A-Za-z0-9_-]`)

// sessionFileName makes a session id safe as a file name.
func sessionFileName(id string) string {
	if len(id) <= 64 && !sessionJunk.MatchString(id) {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:16])
}

func hookStatePath(dir, client, sid string) string {
	return filepath.Join(dir, client+"-"+sessionFileName(sid)+".json")
}

// loadHookState reads a session's state; a missing or broken file is a new
// session.
func loadHookState(path string) hookState {
	var st hookState
	data, err := os.ReadFile(filepath.Clean(path))
	if err == nil && json.Unmarshal(data, &st) != nil {
		st = hookState{}
	}
	return st
}

func saveHookState(path string, st hookState) error {
	return fileutil.WriteAtomic(path, mustJSON(st))
}

// hookLockWait is how long a hook waits for its session's lock.
const hookLockWait = 2 * time.Second

// lockFile serializes hooks of one session (Claude Code runs PostToolUse hooks
// of parallel tool calls at the same time): an OS lock, released with its
// holder, never taken over by a staleness guess.
func lockFile(path string) (func(), error) {
	return fileutil.Lock(path, hookLockWait)
}

// pruneHookState removes state files of sessions not seen for hookStateTTL; a
// lock file only while nobody holds it.
func pruneHookState(dir string, now time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || e.IsDir() || now.Sub(info.ModTime()) <= hookStateTTL {
			continue
		}
		path := filepath.Join(dir, e.Name())
		if strings.HasSuffix(path, ".lock") || strings.HasSuffix(path, ".wait") {
			unlock, ok := fileutil.TryLock(path)
			if !ok {
				continue
			}
			unlock()
		}
		_ = os.Remove(path)
	}
}

// mustJSON encodes v without HTML escaping; v is always encodable here.
func mustJSON(v any) []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return buf.Bytes()
}
