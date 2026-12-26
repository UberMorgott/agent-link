package node

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// Waking an idle Gemini session. agy has neither an inbox nor a queue, and its
// hooks run only inside a turn. When it runs in a Herdr terminal, the node
// types one short line there (`hc send`), which starts a turn; the messages
// come through the session's PreInvocation hook, so the line never carries
// them and a nudge is no delivery. Only a joined session is nudged, once per
// message, and only when everything says the line lands in that conversation's
// empty prompt; in doubt nothing is typed and the message waits, its author
// reading why (nudgeReason).

// TerminalNudger types text into Herdr terminal as a prompt of the agy process
// pid. It returns "" once the prompt is submitted, else why nothing was typed,
// worded for a person.
type TerminalNudger interface {
	Nudge(ctx context.Context, terminal string, pid int, text string) (refused string)
}

// SetTerminalNudger sets how the node wakes idle Gemini sessions (HerdrNudger);
// nil (the default) leaves them to their next event. Set it before Serve or Run.
func (n *Node) SetTerminalNudger(t TerminalNudger) { n.nudger = t }

const (
	// nudgeText is the whole prompt of a nudge.
	nudgeText = "agent-link: в общем чате есть новые сообщения, они показаны ниже. Прочитайте их и, где просят ответа, ответьте."
	// nudgeRetry: a refused nudge is tried again this much later.
	nudgeRetry = 30 * time.Second
	// nudgeMax bounds one nudge.
	nudgeMax = 20 * time.Second
)

// Why a message waits for an idle Gemini session.
const (
	nudgeWaits  = "сеанс сейчас разбудят"
	nudgeUnsure = "не удалось проверить, открыт ли сеанс — попробуем ещё раз"
	nudgeSent   = "сеанс разбужен, но ещё не взял сообщение — получит при следующем обращении"
)

var terminalPattern = regexp.MustCompile(`^t[0-9a-z]{1,15}$`)

// validModel accepts a model name a person can read: one short line.
func validModel(s string) bool {
	return len(s) <= 128 && utf8.ValidString(s) && !strings.ContainsFunc(s, unicode.IsControl)
}

// sessionModel is the model, and its effort when its name says it, live
// session sid runs; empty when unknown.
func (n *Node) sessionModel(sid string) (model, effort string) {
	s, _ := n.SessionLive(sid)
	if s.Provider == ProviderAgy {
		return splitAgyModel(s.Model)
	}
	return s.Model, ""
}

// nudgeBook is the last nudge of each session (memory only).
type nudgeBook struct {
	mu   sync.Mutex
	last map[string]nudgeTry
	// open replaces agyPresence (tests).
	open func(sid string) bool
}

type nudgeTry struct {
	at      time.Time
	running bool
	refused string
}

// conversationOpen reports whether conversation sid is open; an error: nobody
// can tell.
func (b *nudgeBook) conversationOpen(sid string) (bool, error) {
	if b.open != nil {
		return b.open(sid), nil
	}
	if runtime.GOOS != "windows" {
		return true, nil // agyPresence tells only on Windows: the terminal's checks decide
	}
	err := agyPresence(agyHome(), sid)
	if errors.Is(err, errAgyOpen) {
		return true, nil
	}
	return false, err
}

// begin reports whether session sid may be nudged now, and marks it.
func (b *nudgeBook) begin(sid string, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.last[sid]
	if t.running || t.refused != "" && now.Sub(t.at) < nudgeRetry {
		return false
	}
	if b.last == nil {
		b.last = map[string]nudgeTry{}
	}
	b.last[sid] = nudgeTry{at: now, running: true, refused: t.refused}
	return true
}

func (b *nudgeBook) end(sid, refused string) (changed bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	old := b.last[sid].refused
	if refused == "" {
		delete(b.last, sid)
	} else {
		b.last[sid] = nudgeTry{at: time.Now(), refused: refused}
	}
	return old != refused
}

// nudgeReason is why a message still waits for idle session sid, which a
// nudge may wake.
func (n *Node) nudgeReason(sid string) string {
	n.nudges.mu.Lock()
	refused := n.nudges.last[sid].refused
	n.nudges.mu.Unlock()
	if refused != "" {
		return refused
	}
	if s, ok := n.SessionLive(sid); ok && s.Woken {
		return nudgeSent
	}
	return nudgeWaits
}

// nudgeIdle nudges every idle joined session with a terminal that has a
// message no nudge was for yet. Each runs beside the wake loop: a slow
// terminal holds no other session's wake.
func (n *Node) nudgeIdle(ctx context.Context) {
	if n.nudger == nil {
		return
	}
	now := time.Now()
	for _, s := range n.Sessions() {
		if s.Terminal == "" || !s.Idle || s.Woken && now.Sub(s.WokeAt) < inboxWakeGrace || n.JoinedSeat(s.SessionID) == "" {
			continue
		}
		ids := n.nudgeFor(s)
		if len(ids) == 0 || !n.nudges.begin(s.SessionID, now) {
			continue
		}
		go n.nudge(ctx, s, ids)
	}
}

// nudgeFor is the messages waiting for the seat of s that no nudge was for.
func (n *Node) nudgeFor(s Session) []string {
	page, err := n.unreadFor(s.Folder, s.SessionID, "", hookBatchIDs, true, false, AgentFilter{})
	if err != nil {
		return nil
	}
	var out []string
	for _, m := range page.Messages {
		if m.ForSeat != "" && !slices.Contains(s.Nudged, m.ID) {
			out = append(out, m.ID)
		}
	}
	return out
}

func (n *Node) nudge(ctx context.Context, s Session, ids []string) {
	open, err := n.nudges.conversationOpen(s.SessionID)
	if err == nil && !open {
		// agy reports no end of a session (closed, or /clear began another).
		n.nudges.end(s.SessionID, "")
		n.log.Info("a Gemini session is open in no terminal any more", "session", s.SessionID)
		if err := n.EndSession(s.SessionID); err != nil && !errors.Is(err, ErrUnknownSession) {
			n.log.Warn("end a closed Gemini session", "session", s.SessionID, "err", err)
		}
		n.changed("messages")
		return
	}
	refused := nudgeUnsure
	if err == nil {
		nctx, cancel := context.WithTimeout(ctx, nudgeMax)
		defer cancel()
		refused = n.nudger.Nudge(nctx, s.Terminal, s.TerminalPID, nudgeText)
	}
	if refused == "" {
		r := n.sess
		now := time.Now()
		r.mu.Lock()
		if cur := r.sessions[s.SessionID]; cur != nil {
			// Its turn may have begun already: then no wake is pending.
			if cur.Idle && cur.IdleAt.Equal(s.IdleAt) {
				cur.Woken, cur.WokeAt = true, now
				cur.Wakes++
			}
			cur.Nudged = append(cur.Nudged, ids...)
			if over := len(cur.Nudged) - capNotedMax; over > 0 {
				cur.Nudged = slices.Clone(cur.Nudged[over:])
			}
			if err := r.saveLocked(now); err != nil {
				n.log.Warn("save sessions", "err", err)
			}
		}
		r.mu.Unlock()
	}
	changed := n.nudges.end(s.SessionID, refused)
	if refused == "" || changed {
		n.log.Info("idle Gemini session nudged", "session", s.SessionID, "terminal", s.Terminal, "messages", len(ids), "refused", refused)
		n.changed("messages")
	}
}

// HerdrNudger nudges through Herdr's CLI, hc.
type HerdrNudger struct {
	// Run replaces the run of hc with args (tests).
	Run func(ctx context.Context, args ...string) ([]byte, error)
}

// Bounds of one hc call. hc send holds a text back while a person types and
// drops it when its caller ends, so a short bound never types into a draft.
const (
	hcCallMax = 5 * time.Second
	hcSendMax = 8 * time.Second
)

// Refusals of HerdrNudger.
const (
	hcMissing = "сеанс нельзя разбудить: программа hc (Herdr) не найдена — получит при следующем обращении"
	hcGone    = "терминал сеанса закрыт или занят другой программой — получит при следующем обращении"
	hcBusy    = "терминал сеанса занят — разбудим, когда освободится"
	hcDraft   = "в терминале сеанса есть недописанный текст — разбудим, когда строка ввода опустеет"
	hcFailed  = "терминал сеанса не ответил — попробуем ещё раз"
)

// Nudge implements TerminalNudger. hc send submits whatever the prompt holds
// already together with its text, so the prompt must be seen empty first.
func (h HerdrNudger) Nudge(ctx context.Context, terminal string, pid int, text string) string {
	run := h.Run
	if run == nil {
		exe, err := exec.LookPath("hc")
		if err != nil {
			return hcMissing
		}
		run = func(ctx context.Context, args ...string) ([]byte, error) { return runHC(ctx, exe, args) }
	}
	call := func(limit time.Duration, args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		return run(ctx, args...)
	}
	out, err := call(hcCallMax, "get", terminal, "--json")
	if err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 3 { // not_found
			return hcGone
		}
		return hcFailed
	}
	var t struct {
		State      string `json:"state"`
		Foreground struct {
			PID int `json:"pid"`
		} `json:"foreground"`
		Status struct {
			App   string `json:"app"`
			State string `json:"state"`
		} `json:"status"`
	}
	switch {
	case json.Unmarshal(out, &t) != nil:
		return hcFailed
	case t.State != "live" || t.Status.App != "antigravity" || t.Foreground.PID != pid:
		return hcGone
	case t.Status.State != "idle" && t.Status.State != "done":
		return hcBusy
	}
	out, err = call(hcCallMax, "read", terminal, "--lines", "0")
	if err != nil {
		return hcFailed
	}
	if !agyPromptEmpty(string(out)) {
		return hcDraft
	}
	if _, err = call(hcSendMax, "send", terminal, text); err != nil {
		return hcBusy
	}
	return ""
}

// agyPromptEmpty reports whether agy's screen shows its input line, between
// the last two rules, with nothing in it. A hint shown there counts as text:
// it cannot be told from a draft.
func agyPromptEmpty(screen string) bool {
	lines := strings.Split(screen, "\n")
	var rules []int
	for i, l := range lines {
		if l = strings.TrimSpace(l); utf8.RuneCountInString(l) >= 20 && strings.Trim(l, "─") == "" {
			rules = append(rules, i)
		}
	}
	if len(rules) < 2 {
		return false
	}
	from, to := rules[len(rules)-2], rules[len(rules)-1]
	return to-from == 2 && strings.TrimSpace(lines[from+1]) == ">"
}

func runHC(ctx context.Context, exe string, args []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, exe, args...) //nolint:gosec // G204: Herdr's CLI; the terminal id is checked (terminalPattern), the text is nudgeText
	// Outside any terminal: hc marks a text sent from one as that terminal's.
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(strings.ToUpper(kv), "HC_TERMINAL_ID=") })
	hideWindow(cmd)
	return cmd.Output()
}
