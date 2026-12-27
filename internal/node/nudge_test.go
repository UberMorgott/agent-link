package node

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeNudger records nudges and refuses them with refuse.
type fakeNudger struct {
	mu     sync.Mutex
	refuse string
	calls  []string
}

func (f *fakeNudger) Nudge(_ context.Context, terminal string, _ int, text string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, terminal+" "+text)
	return f.refuse
}

func (f *fakeNudger) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// nudgeNode is a seatNode with nudger f; open tells whether conversations are open.
func nudgeNode(t *testing.T, dir string, f *fakeNudger, open func(string) bool) *testNode {
	t.Helper()
	n := newProjectNodeAt(t, "morgott", newTestProject(t), t.TempDir(), listen(t), nil)
	n.SetFolders(dir, nil)
	n.SetTerminalNudger(f)
	n.nudges.open = open
	n.wakeEvery = time.Hour
	n.start(t)
	return n
}

func registerAgyIdle(t *testing.T, n *testNode, dir, terminal string) {
	t.Helper()
	if _, err := n.RegisterSession(SessionRequest{SessionID: "conv", Provider: ProviderAgy, Folder: dir, Wake: WakeNextEvent,
		Idle: true, Model: "gemini-4-neon-high", Terminal: terminal, TerminalPID: 42}); err != nil {
		t.Fatal(err)
	}
}

// An idle joined Gemini session is nudged once per message with the pointer
// text alone; the message stays queued, with a reason, until its hook takes it.
func TestNudgeOncePerMessage(t *testing.T) {
	dir, f := t.TempDir(), &fakeNudger{refuse: hcDraft}
	n := nudgeNode(t, dir, f, func(string) bool { return true })
	s := joinLive(t, n, ProviderAgy, "conv", dir)
	registerAgyIdle(t, n, dir, "t2k")
	c, err := n.NewProjectChat(nil)
	if err != nil {
		t.Fatal(err)
	}
	chat := c.ID
	id := mustAsk(t, n, chat, s.ID)
	nudge := func(want int) {
		t.Helper()
		n.nudgeIdle(t.Context())
		eventually(t, "the nudge", func() bool {
			n.nudges.mu.Lock()
			defer n.nudges.mu.Unlock()
			return f.count() == want && !n.nudges.last["conv"].running
		})
	}
	nudge(1)
	if d := seatDeliveries(t, n, chat, id)["Gemini"]; d.State != "queued" || d.Reason != hcDraft {
		t.Fatalf("refused: %+v", d)
	}
	n.nudgeIdle(t.Context()) // refused a moment ago
	if f.count() != 1 {
		t.Fatal("a refused nudge was repeated at once")
	}
	f.mu.Lock()
	f.refuse = ""
	f.mu.Unlock()
	n.nudges.mu.Lock()
	n.nudges.last["conv"] = nudgeTry{at: time.Now().Add(-nudgeRetry), refused: hcDraft}
	n.nudges.mu.Unlock()
	nudge(2)
	if d := seatDeliveries(t, n, chat, id)["Gemini"]; d.State != "queued" || d.Reason != nudgeSent {
		t.Fatalf("a nudge is no delivery: %+v", d)
	}
	n.sess.mu.Lock()
	n.sess.sessions["conv"].WokeAt = time.Now().Add(-2 * inboxWakeGrace)
	n.sess.mu.Unlock()
	if s, _ := n.SessionLive("conv"); len(n.nudgeFor(s)) != 0 {
		t.Fatal("the same message would be nudged for again")
	}
	if strings.Contains(strings.Join(f.calls, ""), id) || f.calls[1] != "t2k "+nudgeText {
		t.Fatalf("typed %q", f.calls)
	}
	mustAsk(t, n, chat, s.ID)
	nudge(3)
}

// No terminal, no join or a busy session: nothing is typed. A conversation
// open nowhere ends its session.
func TestNudgeOnlyWhereItLands(t *testing.T) {
	dir, f := t.TempDir(), &fakeNudger{}
	var closed atomic.Bool
	n := nudgeNode(t, dir, f, func(string) bool { return !closed.Load() })
	s := joinLive(t, n, ProviderAgy, "conv", dir)
	c, err := n.NewProjectChat(nil)
	if err != nil {
		t.Fatal(err)
	}
	mustAsk(t, n, c.ID, s.ID)
	for _, terminal := range []string{"", "t1; rm", "--force"} {
		registerAgyIdle(t, n, dir, terminal)
		if live, _ := n.SessionLive("conv"); live.Terminal != "" {
			t.Fatalf("terminal %q kept", terminal)
		}
		n.nudgeIdle(t.Context())
	}
	if _, err := n.RegisterSession(SessionRequest{SessionID: "conv", Provider: ProviderAgy, Folder: dir, Terminal: "t2k", TerminalPID: 42}); err != nil {
		t.Fatal(err)
	}
	n.nudgeIdle(t.Context())
	closed.Store(true)
	registerAgyIdle(t, n, dir, "t2k")
	n.nudgeIdle(t.Context())
	eventually(t, "the closed session's end", func() bool { _, ok := n.SessionLive("conv"); return !ok })
	if f.count() != 0 {
		t.Fatalf("typed %q", f.calls)
	}
}

// Live sessions report the model they run; an event that names none keeps it.
func TestJoinedSeatModel(t *testing.T) {
	dir := t.TempDir()
	n := seatNode(t, t.TempDir(), dir, &seatLauncher{})
	for i, c := range []struct{ provider, told, model, effort string }{
		{ProviderAgy, "gemini-4-neon-high", "gemini-4-neon", "high"},
		{ProviderAgy, "Gemini Neon (XHigh)", "Gemini Neon", "xhigh"},
		{ProviderAgy, "gemini-pro-orchestrator", "gemini-pro-orchestrator", ""},
		{ProviderClaude, "claude-opus-5-6", "claude-opus-5-6", ""},
		{ProviderCodex, "bad\nname", "", ""},
		{ProviderCodex, "", "", ""},
	} {
		sid := "s-" + strconv.Itoa(i)
		for _, model := range []string{c.told, ""} {
			if _, err := n.RegisterSession(SessionRequest{SessionID: sid, Provider: c.provider, Folder: dir, Model: model}); err != nil {
				t.Fatal(err)
			}
		}
		if model, effort := n.sessionModel(sid); model != c.model || effort != c.effort {
			t.Errorf("%q: %q %q", c.told, model, effort)
		}
	}
}

const (
	testRule  = "────────────────────────────────"
	emptyAgy  = "● hi\n\n" + testRule + "\n>  \n" + testRule + "\n D:/x  Gemini\n"
	agyIdleJS = `{"state":"live","foreground":{"pid":42},"status":{"app":"antigravity","state":"done"}}`
)

// hc is asked first; it types only into the empty prompt of the same agy
// process, never with --force.
func TestHerdrNudger(t *testing.T) {
	herdrConfig(t, "")
	boom := errors.New("boom")
	for name, c := range map[string]struct {
		get, screen     string
		getErr, sendErr error
		want            string
		sent            bool
	}{
		"idle":            {get: agyIdleJS, screen: emptyAgy, sent: true},
		"draft":           {get: agyIdleJS, screen: strings.Replace(emptyAgy, ">  ", "> dra", 1), want: hcDraft},
		"two line draft":  {get: agyIdleJS, screen: strings.Replace(emptyAgy, ">  ", ">\n  dra", 1), want: hcDraft},
		"unknown screen":  {get: agyIdleJS, screen: "$ ", want: hcDraft},
		"working":         {get: strings.Replace(agyIdleJS, "done", "working", 1), want: hcBusy},
		"another agy":     {get: strings.Replace(agyIdleJS, "42", "43", 1), want: hcGone},
		"another program": {get: strings.Replace(agyIdleJS, "antigravity", "claude", 1), want: hcGone},
		"not live":        {get: strings.Replace(agyIdleJS, `"live"`, `"exited"`, 1), want: hcGone},
		"no answer":       {getErr: boom, want: hcFailed},
		"not json":        {get: "?", want: hcFailed},
		"send held":       {get: agyIdleJS, screen: emptyAgy, sendErr: boom, want: hcBusy, sent: true},
	} {
		t.Run(name, func(t *testing.T) {
			sent := false
			h := HerdrNudger{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				if args[0] == "--help" {
					return []byte(draftHelp), nil
				}
				if _, bounded := ctx.Deadline(); !bounded || slices.Contains(args, "--force") || args[1] != "t2k" {
					t.Errorf("hc %q, bounded %v", args, bounded)
				}
				switch args[0] {
				case "get":
					return []byte(c.get), c.getErr
				case "read":
					return []byte(c.screen), nil
				}
				sent = slices.Equal(args, []string{"send", "t2k", nudgeText})
				return nil, c.sendErr
			}}
			if got := h.Nudge(t.Context(), "t2k", 42, nudgeText); got != c.want || sent != c.sent {
				t.Fatalf("refused %q, sent %v", got, sent)
			}
		})
	}
}

// Nothing is typed where Herdr would not hold it back for a person's draft, or
// nobody can tell; a text it holds is given up before that hold ends.
func TestHerdrNudgerDraftWait(t *testing.T) {
	for name, c := range map[string]struct {
		config, help string
		limit        time.Duration // 0: nothing is typed
	}{
		"no config":     {"", draftHelp, hcSendMax},
		"other keys":    {"notes = false\n[x]\ndraft_wait = 0", draftHelp, hcSendMax},
		"long":          {"draft_wait = 60", draftHelp, hcSendMax},
		"short":         {"draft_wait = 2.5", draftHelp, 1500 * time.Millisecond},
		"off":           {"draft_wait = 0", draftHelp, 0},
		"negative":      {"draft_wait = -1", draftHelp, 0},
		"not a number":  {"draft_wait = \"60\"", draftHelp, 0},
		"nan":           {"draft_wait = nan", draftHelp, 0},
		"broken config": {"draft_wait = 60\n[", draftHelp, 0},
		"older hc":      {"draft_wait = 60", "send <t> <text>", 0},
	} {
		t.Run(name, func(t *testing.T) {
			herdrConfig(t, c.config)
			var limit time.Duration
			h := HerdrNudger{Run: func(ctx context.Context, args ...string) ([]byte, error) {
				switch args[0] {
				case "--help":
					return []byte(c.help), nil
				case "get":
					return []byte(agyIdleJS), nil
				case "read":
					return []byte(emptyAgy), nil
				}
				end, _ := ctx.Deadline()
				limit = time.Until(end)
				return nil, nil
			}}
			want := ""
			if c.limit == 0 {
				want = hcNoHold
			}
			if got := h.Nudge(t.Context(), "t2k", 42, nudgeText); got != want || limit > c.limit || limit < c.limit-time.Second {
				t.Fatalf("refused %q, send bounded by %v", got, limit)
			}
		})
	}
}

// Herdr counts its hold from the last key, which may come right after the screen
// was read: a send ends before that hold does, however long the checks between
// them took, and is not begun when too little of it is left.
func TestHerdrNudgerHoldFromRead(t *testing.T) {
	for wait, sends := range map[string]bool{"4.5": true, "1.2": false, "0.5": false} {
		herdrConfig(t, "draft_wait = "+wait)
		hold, err := time.ParseDuration(wait + "s")
		if err != nil {
			t.Fatal(err)
		}
		var read time.Time
		sent := false
		h := HerdrNudger{Run: func(ctx context.Context, args ...string) ([]byte, error) {
			switch args[0] {
			case "--help":
				return []byte(draftHelp), nil
			case "get":
				return []byte(agyIdleJS), nil
			case "read":
				read = time.Now()
				time.Sleep(300 * time.Millisecond)
				return []byte(emptyAgy), nil
			}
			sent = true
			if end, _ := ctx.Deadline(); end.After(read.Add(hold - hcCancelMargin)) {
				t.Errorf("draft_wait %s: the send ends %v after the read", wait, end.Sub(read))
			}
			return nil, nil
		}}
		want := hcShort
		if sends {
			want = ""
		}
		if got := h.Nudge(t.Context(), "t2k", 42, nudgeText); got != want || sent != sends {
			t.Errorf("draft_wait %s: refused %q, sent %v", wait, got, sent)
		}
	}
}

// The terminal is asked again after its screen was read: a turn or a program
// begun meanwhile is typed into no more.
func TestHerdrNudgerChecksAgain(t *testing.T) {
	for want, later := range map[string]string{
		hcBusy: strings.Replace(agyIdleJS, "done", "working", 1),
		hcGone: strings.Replace(agyIdleJS, "42", "43", 1),
	} {
		herdrConfig(t, "")
		state := agyIdleJS
		h := HerdrNudger{Run: func(_ context.Context, args ...string) ([]byte, error) {
			switch args[0] {
			case "--help":
				return []byte(draftHelp), nil
			case "get":
				return []byte(state), nil
			case "read":
				state = later
				return []byte(emptyAgy), nil
			}
			t.Errorf("typed: hc %q", args)
			return nil, nil
		}}
		if got := h.Nudge(t.Context(), "t2k", 42, nudgeText); got != want {
			t.Errorf("refused %q, want %q", got, want)
		}
	}
}

// draftHelp is what hc --help says of the draft wait.
const draftHelp = "draft_wait = 60: seconds a draft holds sends"

// herdrConfig makes text Herdr's config file ("": there is none).
func herdrConfig(t *testing.T, text string) {
	t.Helper()
	home := t.TempDir()
	for _, k := range []string{"HOME", "USERPROFILE", "APPDATA"} {
		t.Setenv(k, home)
	}
	t.Setenv("HC_DRAFT_MS", "")
	path, err := herdrConfigPath()
	if err != nil || !strings.HasPrefix(path, home) {
		t.Fatal(path, err)
	}
	if text == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}
