package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const fakeAgyEnv = "AGENTLINK_FAKE_AGY"

// fakeAgy is this test binary acting as agy (TestMain): it answers its one
// stream-json message in the shape agy 1.6.4 does, as mode says.
func fakeAgy(mode string, args []string) int {
	arg := func(name string) string {
		if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
			return args[i+1]
		}
		return ""
	}
	in, _ := io.ReadAll(os.Stdin)
	var msg struct {
		Event   string `json:"event"`
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal(in, &msg); err != nil || msg.Event != "user" {
		fmt.Fprintln(os.Stderr, "error: bad input")
		return 1
	}
	if mode == "nologin" {
		fmt.Fprintln(os.Stderr, "error: not signed in")
		return 1
	}
	id := arg("--conversation")
	if id == "" {
		id = "conv-new"
	}
	_ = os.WriteFile(arg("--log-file"), []byte("I1226 x] Propagating selected model override to backend: label=\"Gemini Old (Low)\"\n"+
		"I1226 x] Propagating selected model override to backend: label=\"Gemini Neon (High)\"\n"), 0o600)
	fmt.Printf(`{"event":"init","conversation_id":%q,"init":{"cwd":"x","permission_mode":"always-proceed"}}`+"\n", id)
	step := func(conv, rest string) {
		fmt.Printf(`{"event":"step_update","step_update":{"conversation_id":%q,%s}}`+"\n", conv, rest)
	}
	result := func(status, response, errText string) {
		b, _ := json.Marshal(map[string]any{"event": "result", "result": map[string]any{"conversation_id": id, "status": status, "response": response, "error": errText}})
		fmt.Println(string(b))
	}
	step(id, `"state":"DONE","step_type":"user_input"`)
	step(id, `"state":"ACTIVE","step_type":"tool","tool_name":"run_command"`)
	step("conv-sub", `"state":"ACTIVE","step_type":"tool","tool_name":"view_file"`)
	step(id, `"state":"DONE","step_type":"tool","tool_name":"run_command"`)
	switch mode {
	case "hang":
		time.Sleep(time.Minute)
	case "cut":
		return 0
	case "error":
		result("ERROR", "", "quota exceeded")
		return 1
	case "empty":
		result("SUCCESS", "", "")
	case "exit":
		result("SUCCESS", "half", "")
		return 3
	default:
		wd, _ := os.Getwd()
		result("SUCCESS", "re: "+msg.Message.Content+" in "+filepath.Base(wd), "")
	}
	return 0
}

func agySpec(t *testing.T, mode string) LaunchSpec {
	t.Helper()
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	return LaunchSpec{Provider: ProviderAgy, ProgramPath: os.Args[0], Folder: t.TempDir(), Prompt: "line one\n\"two\"", Seat: "seat-1",
		Env: []string{fakeAgyEnv + "=" + mode}}
}

// A managed Gemini turn: the id from init, the text of the result, the model of
// its log, never a desktop app (NoOpen is off); a later turn resumes its id.
func TestAgyTurn(t *testing.T) {
	spec := agySpec(t, "ok")
	var ids, doing []string
	var answer, model string
	spec.Answer = func(s string) { answer = s }
	spec.Ran = func(m, e string) { model = m + "/" + e }
	spec.Doing = func(k string, _ int) { doing = append(doing, k) }
	run := func() {
		t.Helper()
		if err := (DesktopLauncher{}).Run(t.Context(), spec, func(id string) { ids = append(ids, id) }); err != nil {
			t.Fatal(err)
		}
	}
	run()
	if want := "re: line one\n\"two\" in " + filepath.Base(spec.Folder); answer != want || model != "Gemini Neon/high" ||
		!slices.Equal(doing, []string{AgentThinking, AgentCommand, AgentThinking}) {
		t.Fatalf("answer %q, model %q, doing %v", answer, model, doing)
	}
	spec.ResumeID = "conv-7"
	run()
	if !slices.Equal(ids, []string{"conv-new", "conv-7"}) {
		t.Fatalf("conversations %v", ids)
	}
}

func TestAgyTurnFailures(t *testing.T) {
	for mode, want := range map[string]string{
		"error":   "quota exceeded",
		"exit":    "exit code 3",
		"cut":     "ended without a result",
		"nologin": "not signed in",
	} {
		t.Run(mode, func(t *testing.T) {
			spec := agySpec(t, mode)
			spec.Answer = func(s string) { t.Errorf("a failed turn answered %q", s) }
			if err := (DesktopLauncher{}).Run(t.Context(), spec, func(string) {}); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("err %v, want %q", err, want)
			}
		})
	}
	t.Run("missing", func(t *testing.T) {
		spec := agySpec(t, "ok")
		spec.ProgramPath = filepath.Join(t.TempDir(), "agy.exe")
		if err := (DesktopLauncher{}).Run(t.Context(), spec, func(string) {}); !errors.Is(err, ErrNoAgent) {
			t.Fatalf("missing program: %v", err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		if err := (DesktopLauncher{}).Run(ctx, agySpec(t, "hang"), func(string) {}); !errors.Is(err, ErrTurnTimeout) {
			t.Fatalf("timeout: %v", err)
		}
	})
	t.Run("unknown provider", func(t *testing.T) {
		spec := agySpec(t, "ok")
		spec.Provider = "gpt"
		if err := (DesktopLauncher{}).Run(t.Context(), spec, func(string) { t.Error("started") }); !errors.Is(err, ErrNoAgent) {
			t.Fatalf("unknown provider ran: %v", err)
		}
	})
}

// A Gemini seat through the real launcher: its answer is posted with its model,
// the next turn resumes its conversation; an empty or failed turn keeps the
// question and counts toward the retries.
func TestAgySeatTurns(t *testing.T) {
	spec := agySpec(t, "ok")
	a := newProjectNodeAt(t, "morgott", newTestProject(t), t.TempDir(), listen(t), nil)
	a.SetFolders(spec.Folder, nil)
	a.SetLauncher(DesktopLauncher{ProgramPath: func(string) string { return os.Args[0] }}, ProviderClaude)
	a.wakeEvery = time.Hour
	a.SetSeatEnv(spec.Env)
	a.start(t)
	if _, err := a.AddSeat(SeatRequest{Provider: ProviderAgy, Open: true}); err != nil {
		t.Fatal(err)
	}
	idle := func() bool {
		s := seatByLabel(t, a, "Gemini")
		return s.SessionID == "conv-new" && s.Status != SeatRunning && !s.LastTurn.IsZero()
	}
	eventually(t, "setup turn", idle)
	chat, err := a.NewProjectChat(nil)
	if err != nil {
		t.Fatal(err)
	}
	ask := func() Message {
		t.Helper()
		m, err := a.SendRequest(SendRequest{ChatID: chat.ID, Body: "word?", AuthorKind: AuthorHuman, AskSeats: []string{"Gemini"}})
		if err != nil {
			t.Fatal(err)
		}
		a.seatsDue(t.Context(), time.Now())
		return m
	}
	m := ask()
	eventually(t, "the answer", func() bool { return len(replies(t, a, chat.ID, m.ID)) == 1 && idle() })
	if r := replies(t, a, chat.ID, m.ID)[0]; !strings.Contains(r.Body, "word?") || r.Agent == nil || r.Agent.Provider != ProviderAgy ||
		r.Agent.Label != "Gemini" || r.Agent.Model != "Gemini Neon" || r.Agent.Effort != "high" {
		t.Fatalf("reply %+v by %+v", r.Message, r.Agent)
	}
	for mode, want := range map[string]string{"empty": ErrNoReply.Error(), "error": "quota exceeded"} {
		a.SetSeatEnv([]string{fakeAgyEnv + "=" + mode})
		q := ask()
		eventually(t, mode+" turn fails", func() bool { return seatByLabel(t, a, "Gemini").Fails == 1 && idle() })
		if s := seatByLabel(t, a, "Gemini"); !strings.Contains(s.Error, want) || !slices.Contains(pendingIDs(s), q.ID) || s.RetryAt.IsZero() {
			t.Fatalf("%s: %+v", mode, s)
		}
	}
}

// Nothing of a Gemini seat is taken for Claude's.
func TestAgyIsNoOtherProvider(t *testing.T) {
	if l := DeepLink(ProviderAgy, "c1"); l != "" {
		t.Errorf("deep link %q", l)
	}
	if (DesktopLauncher{}).Direct(ProviderAgy) {
		t.Error("sessions of Gemini open in a desktop app")
	}
	var c AgentCounts
	if c.add(ProviderAgy); c != (AgentCounts{Other: 1}) {
		t.Errorf("counted as %+v", c)
	}
	for name, want := range map[string]string{"claude": ProviderClaude, "codex": ProviderCodex, "agy": ProviderAgy, "gemini": ProviderAgy, "gpt": "", "": ""} {
		if got, ok := ParseProvider(name); got != want || ok != (want != "") {
			t.Errorf("ParseProvider(%q) = %q, %v", name, got, ok)
		}
	}
}

// Without the presence lock a conversation written since the last turn counts
// as open; the node's own turn, an old write or another conversation do not.
func TestAgyOccupied(t *testing.T) {
	home, now := t.TempDir(), time.Now()
	db := filepath.Join(home, "conversations", "c1.db")
	if err := os.MkdirAll(filepath.Dir(db), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(db, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		id         string
		since, now time.Time
		want       bool
	}{
		{"c1", now.Add(-time.Minute), now, true},
		{"c1", now.Add(time.Minute), now, false},
		{"c1", now.Add(-time.Minute), now.Add(2 * occupiedWithin), false},
		{"c2", now.Add(-time.Minute), now, false},
		{"../c1", now.Add(-time.Minute), now, false},
	} {
		if got := agyOccupied(home, c.id, c.since, c.now); got != c.want {
			t.Errorf("%+v: %v", c, got)
		}
	}
}

// A person asks everyone: each seat answers once, and no answer asks another
// seat: nothing is left to run.
func TestHumanAsksAllThreeProviders(t *testing.T) {
	l := &seatLauncher{}
	a := seatNode(t, t.TempDir(), t.TempDir(), l)
	addSeats(t, a)
	if _, err := a.AddSeat(SeatRequest{Provider: ProviderAgy}); err != nil {
		t.Fatal(err)
	}
	quiet := func() bool {
		return !slices.ContainsFunc(a.Seats(), func(s SeatView) bool {
			return s.SessionID == "" || s.Status == SeatRunning || len(s.Pending) > 0
		})
	}
	eventually(t, "the seats are set up", quiet)
	chat, err := a.NewProjectChat(nil)
	if err != nil {
		t.Fatal(err)
	}
	l.set(nil, func(s LaunchSpec) { s.Answer("I am " + s.Provider + "; what do @all think?") })
	setup := len(l.all())
	m, err := a.SendRequest(SendRequest{ChatID: chat.ID, Body: "who are you?", AuthorKind: AuthorHuman, AskSeats: []string{"all"}})
	if err != nil {
		t.Fatal(err)
	}
	a.seatsDue(t.Context(), time.Now())
	eventually(t, "three answers", func() bool { return len(replies(t, a, chat.ID, m.ID)) == 3 && quiet() })
	a.seatsDue(t.Context(), time.Now())
	if got := len(l.all()) - setup; got != 3 || !quiet() {
		t.Fatalf("%d turns for one question, seats %+v", got, a.Seats())
	}
	providers := map[string]bool{}
	for _, r := range replies(t, a, chat.ID, m.ID) {
		providers[r.Agent.Provider] = true
		if len(r.AskSeats)+len(r.Responders) != 0 {
			t.Errorf("the answer of %s asks %v %v", r.Agent.Label, r.AskSeats, r.Responders)
		}
	}
	if len(providers) != 3 {
		t.Fatalf("answers of %v", providers)
	}
}
