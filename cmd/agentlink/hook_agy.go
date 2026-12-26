package main

// agentlink hook agy: connects an open Gemini session (the Antigravity CLI) to
// the shared local chats it joined.
//
//   - SessionStart comes with the first prompt (again after /clear, with a new
//     id), PreInvocation before every request to the model: both keep the
//     session registered, and PreInvocation shows it its unread messages as a
//     user message, which its person sees too.
//   - Stop goes on with the turn only for messages that ask this session, at
//     most hookMaxStopBlocks times in a row; else it reports the session idle,
//     and the node may wake it through its Herdr terminal (node/nudge.go).
//   - There is no event at a session's end.
//
// Like the other hooks it never breaks its session: any failure is silent.

import (
	"encoding/json"
	"io"
	"net"
	"os"
	"regexp"
	"slices"
	"time"

	"github.com/UberMorgott/agent-link/internal/agenthook"
)

// envHerdrTerminal is the Herdr terminal a program runs in.
const envHerdrTerminal = "HC_TERMINAL_ID"

// Windows takes seconds to refuse a connection to a closed local port, and
// these hooks run before every model request: with the app down one event in
// agyDownWait waits agyDialWait, the others not at all.
const (
	agyDialWait = 100 * time.Millisecond
	agyDownWait = 15 * time.Second
)

// agyPrintFlag is a flag of agy's print mode, in Go's flag syntax.
var agyPrintFlag = regexp.MustCompile(`^--?(p|print|prompt|input-format)(=.*)?$`)

// agyProcess is the agy process the hook runs under; tests replace it.
var agyProcess = func() (pid int, args []string) { return agentProcess(hookAgy) }

// agyInput is the part of an agy hook's stdin JSON this command reads.
type agyInput struct {
	Conversation string `json:"conversationId"`
	Root         string `json:"rootConversationId"`
	Cwd          string `json:"cwd"`
	Model        string `json:"modelName"`
	Event        string `json:"hookEventName"`
	// Continued: this Stop ends a turn an earlier Stop continued.
	Continued bool `json:"continuationActive"`
}

// agyHookRun handles one hook event of a Gemini session.
func agyHookRun(stdin io.Reader, stdout io.Writer, env hookEnv) error {
	var in agyInput
	if err := json.NewDecoder(io.LimitReader(stdin, 1<<20)).Decode(&in); err != nil {
		return err
	}
	switch {
	case !slices.Contains(agenthook.AgyEvents, in.Event) || in.Conversation == "":
		return nil
	case in.Root != "" && in.Root != in.Conversation:
		return nil // a subagent
	case os.Getenv(envSeat) != "" || env.project != "":
		return nil // a turn agent-link runs: its prompt has the messages
	}
	pid, args := agyProcess()
	if headlessArgs(hookAgy, args) {
		return nil
	}
	path := hookStatePath(env.dir, hookAgy, in.Conversation)
	unlock, err := lockFile(path + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	if in.Event == evSessionStart {
		pruneHookState(env.dir, env.clock())
	}
	st := loadHookState(path)
	now := env.clock()
	if in.Event != evStop && now.Sub(st.DownAt) < agyDownWait {
		return nil
	}
	st.LastEvent, st.LastEventAt = in.Event, now
	defer func() { _ = saveHookState(path, st) }()
	st.DownAt = time.Time{}
	if c, err := net.DialTimeout("tcp", env.api, agyDialWait); err != nil { //nolint:noctx // bounded by its own timeout
		st.DownAt = now
		return nil
	} else {
		_ = c.Close()
	}
	if in.Model != "" {
		st.Model = in.Model
	}
	terminal := os.Getenv(envHerdrTerminal)
	if pid == 0 {
		terminal = "" // nothing to check the terminal's program against
	}
	moved := st.Terminal != terminal || terminal != "" && st.TerminalPID != pid
	st.Terminal, st.TerminalPID = terminal, pid
	folder := hookFolder(in.Cwd)
	h := &hookSession{env: env, st: &st, sid: in.Conversation, folder: folder, client: hookAgy}
	if in.Event == evStop {
		return h.agyStop(in, stdout)
	}
	if !heartbeat(env, &st, hookAgy, h.sid, folder, moved || in.Event == evSessionStart, false) || in.Event == evSessionStart {
		return nil
	}
	b, err := h.collect(false, false, nil)
	if err != nil {
		return err
	}
	text := withNotes(st.Notes, b.text)
	if text == "" {
		h.reportMain("thinking", "думает", "")
		return nil
	}
	if err := writeWhole(stdout, mustJSON(map[string]any{"injectSteps": []any{map[string]string{"userMessage": text}}})); err != nil {
		return err // not shown: still unread
	}
	st.Notes = nil
	h.accept(b)
	return nil
}

// agyStop answers a Stop: it continues the turn for what asks this session, or
// lets it end.
func (h *hookSession) agyStop(in agyInput, stdout io.Writer) error {
	if !in.Continued {
		h.st.Blocks = 0
	}
	if h.st.Blocks < hookMaxStopBlocks {
		h.asksOnly = true
		b, err := h.collect(true, true, nil)
		if err == nil && b.text != "" {
			if err := writeWhole(stdout, mustJSON(map[string]string{"decision": "continue", "reason": b.text})); err != nil {
				return err
			}
			h.st.Blocks++
			h.accept(b)
			return nil
		}
	}
	h.st.Blocks = 0
	h.idle()
	heartbeat(h.env, h.st, hookAgy, h.sid, h.folder, false, true)
	return nil
}
