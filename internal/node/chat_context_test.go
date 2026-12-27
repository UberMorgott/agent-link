package node

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/UberMorgott/agent-link/internal/humantime"
)

func TestFormatUnreadLocalHeaderAndProjectImplicit(t *testing.T) {
	at := time.Date(2026, 10, 1, 14, 5, 0, 0, time.UTC)
	base := UnreadMessage{
		ChatMessage: ChatMessage{
			Message: Message{
				ID:         "d0eecb9bdf7290b614d2d45701ea62a4",
				ChatID:     "0fc3a02bc5d9515f6bf73f9c048db584",
				From:       "Morgott",
				AuthorKind: AuthorAgent,
				Agent:      &AgentRef{Seat: "seat-codex", Label: "Codex", Provider: ProviderCodex},
				ReplyTo:    "4dd2617d5d197e55c9127f14fa83b3b6",
				Body:       "check the diff",
				CreatedAt:  at,
			},
		},
		AsksYou:       true,
		Project:       "AFIT2MH3RPDI4GNKGWMZMR4UCY",
		SeatLabels:    []string{"Claude Code 2", "Codex", "Gemini"},
		AskSeatLabels: []string{"Gemini"},
	}

	// ProjectImplicit=false: header shows project, seats, asked, reply_to, id.
	shown := FormatUnread(base)
	wantHead := "Morgott · Codex (agent), chat 0fc3a02bc5d9515f6bf73f9c048db584, project AFIT2MH3RPDI4GNKGWMZMR4UCY, seats: Claude Code 2, Codex, Gemini, asked: Gemini, reply_to: 4dd2617d5d197e55c9127f14fa83b3b6, id d0eecb9bdf7290b614d2d45701ea62a4, " + humantime.Format(at) + ":\n"
	if !strings.HasPrefix(shown, wantHead) {
		t.Fatalf("explicit project header:\n got %q\nwant prefix %q", shown, wantHead)
	}

	// ProjectImplicit=true: header omits project while JSON still carries project.
	implicit := base
	implicit.ProjectImplicit = true
	omitted := FormatUnread(implicit)
	if strings.Contains(omitted, "project AFIT2MH3RPDI4GNKGWMZMR4UCY") {
		t.Fatalf("implicit project leaked into header:\n%s", omitted)
	}
	wantImplicit := "Morgott · Codex (agent), chat 0fc3a02bc5d9515f6bf73f9c048db584, seats: Claude Code 2, Codex, Gemini, asked: Gemini, reply_to: 4dd2617d5d197e55c9127f14fa83b3b6, id d0eecb9bdf7290b614d2d45701ea62a4, " + humantime.Format(at) + ":\n"
	if !strings.HasPrefix(omitted, wantImplicit) {
		t.Fatalf("implicit project header:\n got %q\nwant prefix %q", omitted, wantImplicit)
	}
	raw, err := json.Marshal(implicit)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["project"] != base.Project || decoded["project_implicit"] != true {
		t.Fatalf("JSON dropped project fields: %s", raw)
	}

	// WokenBy still matches local header via "id "+m.ID.
	implicit.WakeToken = "toklocal1"
	wake := WakePrompt([]UnreadMessage{implicit}, 0, `C:\work`, implicit.WakeToken)
	if !WokenBy(wake, implicit) {
		t.Fatalf("WokenBy failed on local wake:\n%s", wake)
	}

	// Non-local chat header respects ProjectImplicit and reply_to.
	netMsg := unreadOf("m-net", "KPECTIK", "chat-net", "hi")
	netMsg.Project, netMsg.ReplyTo, netMsg.CreatedAt = "P1", "m-parent", at
	if got := FormatUnread(netMsg); !strings.HasPrefix(got, "KPECTIK (agent), chat chat-net [a, KPECTIK], project P1, reply_to: m-parent, id m-net, ") {
		t.Fatalf("non-local header:\n%s", got)
	}
	netMsg.ProjectImplicit = true
	if got := FormatUnread(netMsg); strings.Contains(got, "project P1") {
		t.Fatalf("non-local implicit project leaked:\n%s", got)
	}

	// Paused hop-limit line stays intact.
	paused := base
	paused.AsksYou, paused.Paused, paused.HopLimit = false, true, 8
	if got := FormatUnread(paused); !strings.Contains(got, "Asked you, paused by the auto-hop limit (8): waits for a person, do not reply.\n") {
		t.Fatalf("paused wording changed:\n%s", got)
	}
}

func TestLocalReplyHints(t *testing.T) {
	stubCLI(t)
	ask := unreadOf("m-1", "Morgott", "c1", "review")
	ask.AsksYou = true
	ask.SeatLabels = []string{"Claude", "Codex"}
	ask.Agent = &AgentRef{Seat: "seat-1", Label: "Codex", Provider: ProviderCodex}

	gotAsk := replyLines([]UnreadMessage{ask}, false, true)
	if !strings.Contains(gotAsk, `Reply: MCP agentlink.send {chat: "c1", reply_to: "m-1", body} (add ask_seats: [...] to ask)`) {
		t.Fatalf("local ask hint:\n%s", gotAsk)
	}

	fyi := ask
	fyi.AsksYou = false
	gotFYI := replyLines([]UnreadMessage{fyi}, false, true)
	if !strings.Contains(gotFYI, `Reply: MCP agentlink.send {chat: "c1", reply_to: "m-1", ask_seats: ["Codex"], body}`) {
		t.Fatalf("local FYI hint:\n%s", gotFYI)
	}

	// Person FYI has no agent seat: uses generic ask_seats hint.
	humanFYI := fyi
	humanFYI.Agent = nil
	humanFYI.AuthorKind = AuthorHuman
	if got := replyLines([]UnreadMessage{humanFYI}, false, true); !strings.Contains(got, `(add ask_seats: [...] to ask)`) {
		t.Fatalf("local human FYI hint:\n%s", got)
	}

	// auto=true toggle stays unchanged for asks.
	if got := replyLines([]UnreadMessage{ask}, true, true); !strings.Contains(got, "Reply to what asks you = your final message of this turn") {
		t.Fatalf("auto toggle changed:\n%s", got)
	}
}

func TestSeatChainContextUnseenAndBounds(t *testing.T) {
	a := seatNode(t, t.TempDir(), t.TempDir(), &seatLauncher{})
	addSeats(t, a) // Claude, Codex
	if _, err := a.AddSeat(SeatRequest{Provider: ProviderAgy, Label: "Gemini", Defer: true}); err != nil {
		t.Fatal(err)
	}
	claude := seatByLabel(t, a, "Claude")
	codex := seatByLabel(t, a, "Codex")
	gemini := seatByLabel(t, a, "Gemini")

	// Bind live sessions for Gemini and Codex so seatUnread works directly.
	a.bindSeat(gemini.Seat, "sess-gem")
	a.bindSeat(codex.Seat, "sess-codex")
	for _, sr := range []SessionRequest{
		{SessionID: "sess-gem", Provider: ProviderAgy, Folder: a.folders.work, Wake: WakeNextEvent, TTLSec: 600},
		{SessionID: "sess-codex", Provider: ProviderCodex, Folder: a.folders.work, Wake: WakeQueue, TTLSec: 600},
	} {
		if _, err := a.RegisterSession(sr); err != nil {
			t.Fatal(err)
		}
	}

	chat, err := a.NewProjectChat(nil)
	if err != nil {
		t.Fatal(err)
	}
	send := func(r SendRequest) Message {
		t.Helper()
		r.ChatID = chat.ID
		m, err := a.SendRequest(r)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}

	// Turn 0 (root): human asks Claude Code (unseen by Gemini).
	m0 := send(SendRequest{Body: "root task\nwith newline", AuthorKind: AuthorHuman, AskSeats: []string{claude.ID}})
	// Turn 1: Claude replies to root and asks Gemini -> Gemini reads & acks it (SeatRead[gemini] set!).
	m1 := send(SendRequest{Body: "claude asks gemini", AuthorKind: AuthorAgent, Seat: claude.ID, ReplyTo: m0.ID, AskSeats: []string{gemini.ID}})
	if _, err := a.Ack(chat.ID, AckRequest{IDs: []string{m1.ID}, SessionID: "sess-gem"}); err != nil {
		t.Fatal(err)
	}
	// Turn 2: Gemini's own reply in the chain (authored by gemini -> must be excluded).
	m2 := send(SendRequest{Body: "gemini own turn", AuthorKind: AuthorAgent, Seat: gemini.ID, ReplyTo: m1.ID, AskSeats: []string{codex.ID}})
	// Turn 3: Codex replies to Gemini's turn (FYI to Gemini), Gemini acks it (LeaseAcked, NOT in SeatRead because AskSeats was empty).
	m3 := send(SendRequest{Body: "codex fyi seen via lease", AuthorKind: AuthorAgent, Seat: codex.ID, ReplyTo: m2.ID})
	if err := a.leases.ack(gemini.ID, nil, map[string]bool{m3.ID: true}, time.Now()); err != nil {
		t.Fatal(err)
	}
	a.seatAck("", gemini.ID, []string{m3.ID}, nil)
	// Turn 4: Claude posts an unseen ask to Codex (not seen by Gemini).
	m4 := send(SendRequest{Body: "unseen middle 1", AuthorKind: AuthorAgent, Seat: claude.ID, ReplyTo: m3.ID, AskSeats: []string{codex.ID}})
	// Turn 5: Codex posts an unseen ask to Claude (not seen by Gemini).
	m5 := send(SendRequest{Body: "unseen middle 2", AuthorKind: AuthorAgent, Seat: codex.ID, ReplyTo: m4.ID, AskSeats: []string{claude.ID}})
	// Turn 6: Claude posts an unseen ask to Codex (not seen by Gemini).
	m6 := send(SendRequest{Body: "unseen latest prior", AuthorKind: AuthorAgent, Seat: claude.ID, ReplyTo: m5.ID, AskSeats: []string{codex.ID}})
	// Turn 7 (in current batch for Gemini as FYI): Codex replies to m2 (Gemini's msg) so it's queued to Gemini as FYI.
	m7 := send(SendRequest{Body: "in-batch fyi", AuthorKind: AuthorAgent, Seat: codex.ID, ReplyTo: m2.ID})
	// Turn 8 (current ask for Gemini): Codex asks Gemini.
	m8 := send(SendRequest{Body: "final question for gemini", AuthorKind: AuthorAgent, Seat: codex.ID, ReplyTo: m6.ID, AskSeats: []string{gemini.ID}})

	page, err := a.UnreadFor(a.folders.work, "sess-gem", "", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Messages) != 2 {
		t.Fatalf("want 2 pending msgs for gemini (m7 FYI + m8 ask), got %d: %+v", len(page.Messages), page.Messages)
	}
	// m7 is FYI -> no ChainContext.
	if page.Messages[0].ID != m7.ID || len(page.Messages[0].ChainContext) != 0 {
		t.Fatalf("FYI should be m7 with no ChainContext: %+v", page.Messages[0])
	}
	gotAsk := page.Messages[1]
	if gotAsk.ID != m8.ID {
		t.Fatalf("expected m8, got %s", gotAsk.ID)
	}
	if !slices.Equal(gotAsk.SeatLabels, []string{"Claude", "Codex", "Gemini"}) {
		t.Fatalf("SeatLabels = %v", gotAsk.SeatLabels)
	}
	if !slices.Equal(gotAsk.AskSeatLabels, []string{"Gemini"}) {
		t.Fatalf("AskSeatLabels = %v", gotAsk.AskSeatLabels)
	}
	// Unseen prior chain records are [m0, m4, m5, m6] (m1=SeatRead, m2=own, m3=LeaseAcked, m7=inBatch).
	// Cap ContextMaxMsgs=3 picks [unseen[0], unseen[len-2], unseen[len-1]] = [m0, m5, m6].
	if len(gotAsk.ChainContext) != 3 {
		t.Fatalf("ChainContext len = %d, want 3: %+v", len(gotAsk.ChainContext), gotAsk.ChainContext)
	}
	wantIDs := []string{m0.ID, m5.ID, m6.ID}
	gotIDs := []string{gotAsk.ChainContext[0].ID, gotAsk.ChainContext[1].ID, gotAsk.ChainContext[2].ID}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("ChainContext IDs = %v, want %v", gotIDs, wantIDs)
	}
	if strings.Contains(gotAsk.ChainContext[0].Text, "\n") || gotAsk.ChainContext[0].Text != "root task with newline" {
		t.Fatalf("newline not collapsed: %q", gotAsk.ChainContext[0].Text)
	}
	rendered := FormatUnread(gotAsk)
	if !strings.Contains(rendered, "Context (chain "+shortID(m0.ID)+", 3 unseen):\n") {
		t.Fatalf("missing context header:\n%s", rendered)
	}
	if !strings.Contains(rendered, "id "+m8.ID) {
		t.Fatalf("missing id for WokenBy:\n%s", rendered)
	}

	// All-seen chain -> ChainContext is nil (no Context block).
	allSeen := send(SendRequest{Body: "direct root", AuthorKind: AuthorHuman, AskSeats: []string{gemini.ID}})
	if _, err := a.Ack(chat.ID, AckRequest{IDs: []string{allSeen.ID}, SessionID: "sess-gem"}); err != nil {
		t.Fatal(err)
	}
	replyAllSeen := send(SendRequest{Body: "follow-up after seen root", AuthorKind: AuthorAgent, Seat: codex.ID, ReplyTo: allSeen.ID, AskSeats: []string{gemini.ID}})
	page2, err := a.UnreadFor(a.folders.work, "sess-gem", "", 20)
	if err != nil {
		t.Fatal(err)
	}
	var found *UnreadMessage
	for i := range page2.Messages {
		if page2.Messages[i].ID == replyAllSeen.ID {
			found = &page2.Messages[i]
		}
	}
	if found == nil {
		t.Fatalf("replyAllSeen not in unread: %+v", page2.Messages)
	}
	if len(found.ChainContext) != 0 || strings.Contains(FormatUnread(*found), "Context (chain") {
		t.Fatalf("all-seen chain should omit context: %+v\n%s", found.ChainContext, FormatUnread(*found))
	}

	// Pending messages it has without a receipt are no context either: in its
	// wake's prompt, in its turn, or read while paused. A pointer names none.
	has := send(SendRequest{Body: "ask it has", AuthorKind: AuthorAgent, Seat: codex.ID, ReplyTo: allSeen.ID, AskSeats: []string{gemini.ID}})
	next := send(SendRequest{Body: "next ask", AuthorKind: AuthorAgent, Seat: codex.ID, ReplyTo: has.ID, AskSeats: []string{gemini.ID}})
	inContext := func(mark *hold, shown bool) bool {
		t.Helper()
		st := a.seats
		st.mu.Lock()
		delete(st.marks, seatKey(gemini.ID, has.ID))
		if mark != nil {
			st.marks[seatKey(gemini.ID, has.ID)] = *mark
		}
		var pend SeatPending
		s := st.getLocked(gemini.ID)
		for i := range s.Pending {
			if s.Pending[i].ID == has.ID {
				s.Pending[i].Shown = shown
			}
			if s.Pending[i].ID == next.ID {
				pend = s.Pending[i]
			}
		}
		st.mu.Unlock()
		um, _, ok := a.seatMessage(gemini.ID, pend)
		if !ok {
			t.Fatal("no pending ask")
		}
		um.AsksYou = true // whatever the hop limit
		msgs := []UnreadMessage{um}
		a.attachChainContext(gemini.ID, msgs)
		return slices.ContainsFunc(msgs[0].ChainContext, func(e ChainExcerpt) bool { return e.ID == has.ID })
	}
	now := time.Now()
	for _, c := range []struct {
		name  string
		mark  *hold
		shown bool
		want  bool
	}{
		{"unseen", nil, false, true},
		{"pointer wake", &hold{kind: holdWake, token: "p-0123456789abcdef", at: now}, false, true},
		{"wake prompt", &hold{kind: holdWake, token: "tok", at: now}, false, false},
		{"node's turn", &hold{kind: holdTurn, at: now}, false, false},
		{"read while paused", nil, true, false},
	} {
		if got := inContext(c.mark, c.shown); got != c.want {
			t.Errorf("%s: in the context %v, want %v", c.name, got, c.want)
		}
	}

	// seatBatch also populates SeatLabels, AskSeatLabels, and ChainContext.
	claudeSeat := seatByLabel(t, a, "Claude")
	batch := a.seatBatch(claudeSeat.Seat)
	if len(batch) == 0 || len(batch[0].SeatLabels) != 3 {
		t.Fatalf("seatBatch missing SeatLabels: %+v", batch)
	}

	// AskSeatLabels fallback: removed seat resolves via left[id], unknown via raw id.
	if err := a.RemoveSeat(codex.ID); err != nil {
		t.Fatal(err)
	}
	_, askedResolved := a.seatMessageLabels(chatRecord{
		Message:  Message{AskSeats: []string{gemini.ID, codex.ID, "seat-read-only", "seat-raw"}},
		SeatRead: map[string]string{"seat-read-only": "Old Reader"},
	})
	if !slices.Equal(askedResolved, []string{"Gemini", "Codex", "Old Reader", "seat-raw"}) {
		t.Fatalf("AskSeatLabels resolution = %v", askedResolved)
	}
}

func TestContextBoundsUTF8AndFitUnread(t *testing.T) {
	// Long Cyrillic + emoji text: collapse newlines, trim to <=280 runes, valid UTF-8.
	longText := strings.Repeat("Привет🚀\n", 80) // 640 runes with newlines and 4-byte emoji
	trimmed := collapseContextText(longText, ContextMaxLine)
	if !utf8.ValidString(trimmed) || utf8.RuneCountInString(trimmed) > ContextMaxLine || !strings.HasSuffix(trimmed, "…") || strings.Contains(trimmed, "\n") {
		t.Fatalf("trimmed invalid: len=%d valid=%v text=%q", utf8.RuneCountInString(trimmed), utf8.ValidString(trimmed), trimmed)
	}

	// 3 entries each at 280 runes + label overhead (~309 runes each = 927 > 900) must fit <= 900 runes.
	entries := []ChainExcerpt{
		{ID: "11111111aaaaaaaa", Author: "Claude Code 2", Text: trimmed},
		{ID: "22222222bbbbbbbb", Author: "Claude Code 2", Text: trimmed},
		{ID: "33333333cccccccc", Author: "Claude Code 2", Text: trimmed},
	}
	fitted := fitContextBudget(entries, ContextBudget)
	total := 0
	for _, e := range fitted {
		line := formatContextLine(e)
		if !utf8.ValidString(line) {
			t.Fatalf("invalid utf8 in %q", line)
		}
		total += utf8.RuneCountInString(line)
	}
	if len(fitted) != 3 || total > ContextBudget {
		t.Fatalf("fitted len=%d total=%d (budget %d)", len(fitted), total, ContextBudget)
	}

	// Huge author overhead forces dropping oldest non-root entry to stay <= ContextBudget.
	huge := []ChainExcerpt{
		{ID: "root1234", Author: strings.Repeat("Я", 320), Text: "root text"},
		{ID: "mid12345", Author: strings.Repeat("Б", 320), Text: "middle text"},
		{ID: "last1234", Author: strings.Repeat("В", 320), Text: "latest text"},
	}
	dropped := fitContextBudget(huge, ContextBudget)
	total = 0
	for _, e := range dropped {
		total += utf8.RuneCountInString(formatContextLine(e))
	}
	if len(dropped) != 2 || dropped[0].ID != "root1234" || dropped[1].ID != "last1234" || total > ContextBudget {
		t.Fatalf("huge overhead: len=%d ids=%+v total=%d", len(dropped), dropped, total)
	}

	// FitUnread counts ChainContext inside FormatBudget=4500.
	m1 := unreadOf("m-1", "b", "c1", strings.Repeat("a", 2000))
	m1.ChainContext = fitted // ~900 runes -> m1 ~3000 runes
	m2 := unreadOf("m-2", "b", "c1", strings.Repeat("b", 2000))
	if n := FitUnread([]UnreadMessage{m1, m2}); n != 1 {
		t.Fatalf("FitUnread = %d, want 1 (ChainContext must count toward FormatBudget)", n)
	}
}

func TestRenderMCPTrueVsFalse(t *testing.T) {
	stubCLI(t)
	ask := unreadOf("m-1", "b", "chat-1", "check this")
	ask.AsksYou = true
	ask.Project = "PROJ1"

	for _, mode := range []string{RenderBatch, RenderStop, RenderWake} {
		// MCP=true: no CLI fallback, no PowerShellNote; RenderWake rest>0 uses MCP unread hint.
		resMCP, err := Render(RenderRequest{Messages: []UnreadMessage{ask}, Total: 3, Mode: mode, Token: "tok12345", Folder: `C:\work`, SessionID: "s-1", MCP: true})
		if err != nil {
			t.Fatalf("mode %q MCP=true: %v", mode, err)
		}
		if strings.Contains(resMCP.Text, "agentlink.exe") || strings.Contains(resMCP.Text, "CLI (pwsh &)") || strings.Contains(resMCP.Text, "(PowerShell:") {
			t.Fatalf("mode %q MCP=true leaked CLI:\n%s", mode, resMCP.Text)
		}
		if mode == RenderWake && !strings.Contains(resMCP.Text, `MCP agentlink.unread {project: "PROJ1"}`) {
			t.Fatalf("RenderWake MCP=true missing unread hint:\n%s", resMCP.Text)
		}

		// MCP=false reply-only (Total=1, rest=0): inline CLI (pwsh &), NO trailing PowerShellNote.
		resReplyOnly, err := Render(RenderRequest{Messages: []UnreadMessage{ask}, Total: 1, Mode: mode, Token: "tok12345", Folder: `C:\work`, SessionID: "s-1", MCP: false})
		if err != nil {
			t.Fatalf("mode %q MCP=false reply-only: %v", mode, err)
		}
		if !strings.Contains(resReplyOnly.Text, `CLI (pwsh &): "C:\apps\agentlink.exe" send`) {
			t.Fatalf("mode %q MCP=false missing inline CLI:\n%s", mode, resReplyOnly.Text)
		}
		if strings.Contains(resReplyOnly.Text, "(PowerShell:") {
			t.Fatalf("mode %q MCP=false reply-only should omit PowerShellNote:\n%s", mode, resReplyOnly.Text)
		}

		// MCP=false with rest>0: has UnreadCommand AND trailing PowerShellNote.
		resMore, err := Render(RenderRequest{Messages: []UnreadMessage{ask}, Total: 3, Mode: mode, Token: "tok12345", Folder: `C:\work`, SessionID: "s-1", MCP: false})
		if err != nil {
			t.Fatalf("mode %q MCP=false rest>0: %v", mode, err)
		}
		if !strings.Contains(resMore.Text, "(PowerShell: start these commands with &)") {
			t.Fatalf("mode %q MCP=false rest>0 missing PowerShellNote:\n%s", mode, resMore.Text)
		}
	}
}

func TestRenderMeasuredSizes(t *testing.T) {
	stubCLI(t)
	body64 := "Check whether the weekly GC clock jump guard covers local chats." // 64 chars
	mk := func(id string) UnreadMessage {
		m := unreadOf(id, "Morgott", "0fc3a02bc5d9515f6bf73f9c048db584", body64)
		m.Agent = &AgentRef{Label: "Codex", Provider: ProviderCodex, Seat: "seat-codex"}
		m.AsksYou = true
		m.Project = "AFIT2MH3RPDI4GNKGWMZMR4UCY"
		m.ProjectImplicit = true
		m.SeatLabels = []string{"Claude Code 2", "Codex", "Gemini"}
		m.AskSeatLabels = []string{"Gemini"}
		return m
	}
	one := []UnreadMessage{mk("11112222333344445555666677778888")}
	three := []UnreadMessage{
		mk("11112222333344445555666677778881"),
		mk("11112222333344445555666677778882"),
		mk("11112222333344445555666677778883"),
	}
	for _, tc := range []struct {
		name string
		msgs []UnreadMessage
		mcp  bool
	}{
		{"1-msg MCP=true", one, true},
		{"1-msg MCP=false", one, false},
		{"3-batched MCP=true", three, true},
		{"3-batched MCP=false", three, false},
	} {
		res, err := Render(RenderRequest{Messages: tc.msgs, Total: len(tc.msgs), Mode: RenderBatch, MCP: tc.mcp})
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: %d chars (~%d tok)", tc.name, len(res.Text), (len(res.Text)+3)/4)
	}
	withCtx := mk("d0eecb9bdf7290b614d2d45701ea62a4")
	withCtx.ReplyTo = "4dd2617d5d197e55c9127f14fa83b3b6"
	withCtx.RootID = "4dd2617d5d197e55c9127f14fa83b3b6"
	withCtx.ChainContext = []ChainExcerpt{
		{ID: "4dd2617d5d197e55c9127f14fa83b3b6", Author: "Claude Code 2", Text: "Codex review feat/weekly-clean; Gemini write spec 5-6; then swap."},
		{ID: "8e62a9fcae37b57b15045d53f7b07235", Author: "Codex", Text: "BLOCK: missing left_scope accepts solo network project; moveToLeft follows links."},
	}
	resCtx, err := Render(RenderRequest{Messages: []UnreadMessage{withCtx}, Total: 1, Mode: RenderBatch, MCP: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("sample ask+context (%d chars, ~%d tok):\n%s", len(resCtx.Text), (len(resCtx.Text)+3)/4, resCtx.Text)
}
