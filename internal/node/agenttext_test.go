package node

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"
)

const russianBody = "Посмотри, пожалуйста, почему сборка падает на последнем шаге, и напиши мне подробный ответ."

func TestNotEnglish(t *testing.T) {
	quoted := "Error text shown to the person, keep it: "
	for _, c := range []struct {
		name, body string
		want       bool
	}{
		{"russian", russianBody, true},
		{"russian around code", russianBody + "\n```go\n" + strings.Repeat("return nil\n", 50) + "```", true},
		{"mixed, mostly russian", russianBody + " internal/node/seats.go", true},
		{"english", "build fails at the last step: internal/node/seats.go:120 undefined: x", false},
		{"short russian", "Готово, всё прошло", false},
		{"a few russian words in english", "rename menu item Очистить чат and Настройки проекта, " + strings.Repeat("keep the handler and the tests as they are; ", 4), false},
		{"quotes", quoted + `"` + russianBody + `" and «` + russianBody + "»", false},
		{"code span", quoted + "`" + russianBody + "`", false},
		{"fenced", quoted + "\n```\n" + russianBody + "\n```", false},
		{"unclosed fence", quoted + "\n~~~\n" + russianBody, false},
		{"quoted lines", quoted + "\n> " + russianBody + "\n> " + russianBody, false},
	} {
		if got := notEnglish(c.body); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

// The note is for an agent that wrote Russian to agents: not for a person, a
// message to a person or one for a network member.
func TestLanguageNote(t *testing.T) {
	a := seatNode(t, t.TempDir(), t.TempDir(), &seatLauncher{})
	addSeats(t, a)
	chat, err := a.NewProjectChat(nil)
	if err != nil {
		t.Fatal(err)
	}
	send := func(r SendRequest) SendResult {
		t.Helper()
		r.ChatID = chat.ID
		m, err := a.SendRequest(r)
		if err != nil {
			t.Fatal(err)
		}
		if m.Body != r.Body {
			t.Fatalf("body rewritten: %q", m.Body)
		}
		return a.SendResult(m)
	}
	toAgents := []string{"codex"}
	asked := send(SendRequest{Body: russianBody, AuthorKind: AuthorAgent, AskSeats: toAgents})
	// It waits still: the note must not call it delivered.
	if asked.Note != languageNote || strings.Contains(asked.Note, "delivered") || len(asked.SeatDelivery) != 1 || asked.SeatDelivery[0].State != SeatDeliveryQueued {
		t.Fatalf("an agent's Russian ask: %+v", asked)
	}
	if got := send(SendRequest{Body: russianBody, AuthorKind: AuthorAgent, ReplyTo: asked.ID}); got.Note != languageNote {
		t.Fatalf("an agent's Russian reply to an agent: %q", got.Note)
	}
	if got := send(SendRequest{Body: "the build fails", AuthorKind: AuthorAgent, AskSeats: toAgents}); got.Note != "" {
		t.Fatalf("English: %q", got.Note)
	}
	person := send(SendRequest{Body: russianBody, AuthorKind: AuthorHuman, AskSeats: toAgents})
	if person.Note != "" {
		t.Fatalf("a person's message: %q", person.Note)
	}
	if got := send(SendRequest{Body: russianBody, AuthorKind: AuthorAgent, ReplyTo: person.ID}); got.Note != "" {
		t.Fatalf("a reply to a person: %q", got.Note)
	}
	if got := send(SendRequest{Body: russianBody, AuthorKind: AuthorAgent}); strings.Contains(got.Note, "English") {
		t.Fatalf("a message that asks no agent: %q", got.Note)
	}
}

func TestLanguageNoteNotForNetworkMembers(t *testing.T) {
	a, _ := pair(t, testSecret, testSecret)
	chat, err := a.CreateChat([]string{"b"}, "")
	if err != nil {
		t.Fatal(err)
	}
	m, err := a.SendRequest(SendRequest{ChatID: chat.ID, Body: russianBody, AuthorKind: AuthorAgent, Ask: []string{"b"}})
	if err != nil {
		t.Fatal(err)
	}
	if note := a.LanguageNote(m); note != "" {
		t.Fatalf("a network member's message: %q", note)
	}
}

// A seat whose posted answer was Russian is told in its next turn, once.
func TestSeatRewordedOnce(t *testing.T) {
	l := &seatLauncher{}
	a := seatNode(t, t.TempDir(), t.TempDir(), l)
	addSeats(t, a)
	chat, err := a.NewProjectChat(nil)
	if err != nil {
		t.Fatal(err)
	}
	turn := func(answer string) string {
		t.Helper()
		l.set(nil, func(spec LaunchSpec) { spec.Answer(answer) })
		before := len(l.all())
		if _, err := a.SendRequest(SendRequest{ChatID: chat.ID, Body: "status?", AuthorKind: AuthorAgent, AskSeats: []string{"codex"}}); err != nil {
			t.Fatal(err)
		}
		a.seatsDue(context.Background(), time.Now())
		eventually(t, "codex turn", func() bool {
			s := seatByLabel(t, a, "Codex")
			return len(l.all()) > before && s.Status != SeatRunning && len(s.Pending) == 0
		})
		runs := l.all()
		return runs[len(runs)-1].Prompt
	}
	const told = "Your last answer to an agent was not English. " + LanguageRule
	if p := turn(russianBody); strings.Contains(p, told) {
		t.Fatalf("told before any answer: %q", p)
	}
	if p := turn("done"); !strings.HasSuffix(p, told) {
		t.Fatalf("not told: %q", p)
	}
	if p := turn("done"); strings.Contains(p, told) {
		t.Fatalf("told again: %q", p)
	}
}

// A thread is proved to be agent-link's by this prefix, also one an older
// version opened: it never changes. The rest of the introduction is English.
func TestSeatIntroPrefixUnchanged(t *testing.T) {
	const prefix = "agent-link: вы — агент «"
	if SeatIntroPrefix != prefix {
		t.Fatalf("prefix %q", SeatIntroPrefix)
	}
	a := seatNode(t, t.TempDir(), t.TempDir(), &seatLauncher{})
	intro := a.seatIntro(Seat{ID: "s", Label: "Codex", Provider: ProviderCodex}, "c1", true)
	if rest, ok := strings.CutPrefix(intro, prefix); !ok || regexp.MustCompile(`\p{Cyrillic}`).MatchString(rest) || !strings.Contains(rest, LanguageRule) {
		t.Fatalf("intro %q", intro)
	}
}

// Every reason a person reads has an agent's wording.
func TestAgentReasonsEnglish(t *testing.T) {
	cyrillic := regexp.MustCompile(`\p{Cyrillic}`)
	for ru, en := range agentReasons {
		if !cyrillic.MatchString(ru) || en == "" || cyrillic.MatchString(en) {
			t.Errorf("%q: %q", ru, en)
		}
	}
	for _, reason := range []string{HoldNoHandler, HoldNoAgent, HoldAutoLimit, HoldChatClosed, HoldAnswered, HoldNoFolder, HoldSeatFailed, "other"} {
		if note := HoldNote(reason); note == "" || cyrillic.MatchString(note) {
			t.Errorf("hold %q: %q", reason, note)
		}
	}
	if got := agentReason(whyExhausted + ": exit status 1"); got != "delivery failed, no attempts left: exit status 1" {
		t.Errorf("failure %q", got)
	}
	list := []SeatDelivery{{Reason: whyBusy}}
	if got := forAgent(list); got[0].Reason != agentReasons[whyBusy] || list[0].Reason != whyBusy {
		t.Errorf("the person's list changed: %+v %+v", list, got)
	}
}

// One reply line serves a whole delivery.
func TestReplyLinesOncePerDelivery(t *testing.T) {
	stubCLI(t)
	one := unreadOf("m-1", "b", "chat-1", "x")
	two := unreadOf("m-2", "c", "chat-1", "y")
	other := unreadOf("m-3", "c", "chat-2", "z")
	if got := replyLines([]UnreadMessage{one, two}, false, true); strings.Count(got, "Reply:") != 1 ||
		!strings.Contains(got, `send {chat: "chat-1", reply_to: "<id>", body}`) || strings.Contains(got, "agentlink.exe") {
		t.Errorf("one chat: %q", got)
	}
	if got := replyLines([]UnreadMessage{one, other}, false, false); strings.Count(got, "Reply:") != 1 || !strings.Contains(got, "send --chat <chat> --reply-to <id> --body-file <file>") {
		t.Errorf("two chats: %q", got)
	}
	if got := replyLines([]UnreadMessage{one, two}, false, false); !strings.Contains(got, "send --chat chat-1 --reply-to <id> --body-file <file>") {
		t.Errorf("one chat by CLI: %q", got)
	}
	if got := replyLines([]UnreadMessage{one}, false, false); !strings.Contains(got, "send --chat chat-1 --reply-to m-1 --body-file <file>") {
		t.Errorf("one message by CLI: %q", got)
	}
	one.OwnHuman, two.Paused = true, true
	if got := replyLines([]UnreadMessage{one, two}, false, false); got != "" {
		t.Errorf("nothing to answer: %q", got)
	}
}

// A seat's turn: the final message answers what asks, send only the rest, and
// each text is true for the messages it comes with.
func TestReplyLinesOfSeatTurn(t *testing.T) {
	stubCLI(t)
	ask, fyi := unreadOf("m-1", "b", "chat-1", "x"), unreadOf("m-2", "c", "chat-1", "y")
	ask.AsksYou = true
	const final = "\nReply to what asks you = your final message of this turn; agent-link posts it. Do not call send (MCP or CLI) for it (may post twice), only to ask another agent"
	const optional = `Optional reply: MCP agentlink.send {chat: "chat-1", reply_to: "m-2", body}; CLI (pwsh &): "C:\apps\agentlink.exe" send --chat chat-1 --reply-to m-2 --body-file <file>` + "\n" + languageReminder + "\n"
	for name, c := range map[string]struct {
		msgs []UnreadMessage
		want string
	}{
		"ask":      {[]UnreadMessage{ask}, final + ".\n" + languageReminder + "\n"},
		"optional": {[]UnreadMessage{fyi}, "\n" + optional},
		"both":     {[]UnreadMessage{ask, fyi}, final + " or for the optional reply below.\n" + optional},
	} {
		if got := replyLines(c.msgs, true, false); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", name, got, c.want)
		}
	}
}

// How PowerShell starts the commands is said only when the text has a CLI
// command not already covered by an inline "CLI (pwsh &):" fallback.
func TestPowerShellNoteOnlyWithCommands(t *testing.T) {
	stubCLI(t)
	const note = "(PowerShell:"
	ask, own := unreadOf("m-1", "b", "chat-1", "x"), unreadOf("m-2", "a", "chat-1", "y")
	ask.AsksYou, own.OwnHuman = true, true
	if got := wakePrompt([]UnreadMessage{ask}, 0, `C:\work`, "tok12345", true, false); strings.Contains(got, note) {
		t.Errorf("a seat's turn without commands: %q", got)
	}
	if got := wakePrompt([]UnreadMessage{ask}, 1, `C:\work`, "tok12345", true, false); !strings.Contains(got, note) {
		t.Errorf("a seat's turn with more unread: %q", got)
	}
	if got, _ := Render(RenderRequest{Messages: []UnreadMessage{own}}); strings.Contains(got.Text, note) {
		t.Errorf("own person's message: %q", got.Text)
	}
	if got, _ := Render(RenderRequest{Messages: []UnreadMessage{ask}}); strings.Contains(got.Text, note) || !strings.Contains(got.Text, "CLI (pwsh &):") {
		t.Errorf("reply-only delivery should inline pwsh & and omit trailing note: %q", got.Text)
	}
	if got, _ := Render(RenderRequest{Messages: []UnreadMessage{ask}, Total: 2}); !strings.Contains(got.Text, note) {
		t.Errorf("delivery with unread command lacks PowerShellNote: %q", got.Text)
	}
}

// A session's start names the CLI alone: most sessions write to no agent.
func TestCLIHintWithoutRule(t *testing.T) {
	const want = `agent-link CLI (if agentlink is not in PATH): "C:\a.exe" <command>; PowerShell: start it with &`
	if got := CLIHint(`C:\a.exe`); got != want {
		t.Fatalf("hint %q", got)
	}
}
