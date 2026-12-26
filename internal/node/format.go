package node

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/UberMorgott/agent-link/internal/humantime"
)

// The text an agent session gets for its unread messages: the hooks inject it
// (agentlink hook) and the node queues it as the prompt that wakes an idle
// session (wakeIdle), so both read the same.

// Limits of the text for a session.
const (
	// FormatBudget: runes of message text in one batch (Codex: ~2500 tokens
	// per hook output).
	FormatBudget = 4500
	// FormatMaxBody: runes of one message body.
	FormatMaxBody = 2500
	// ContextMaxMsgs bounds unseen prior chain turns attached to an ask.
	ContextMaxMsgs = 3
	// ContextMaxLine bounds one chain context excerpt in runes.
	ContextMaxLine = 280
	// ContextBudget bounds total runes of rendered chain context lines.
	ContextBudget = 900
)

// FormatUnread is one message for the model: who wrote it, where, the text
// and whether it asks an answer. How to answer is said once per delivery
// (replyLines).
func FormatUnread(m UnreadMessage) string { return formatUnread(m, false) }

// formatUnread is FormatUnread; mcp names the MCP tools instead of the CLI
// (RenderRequest.MCP).
func formatUnread(m UnreadMessage, mcp bool) string {
	if m.EndedAgent {
		return EndedAgentPointer(m, mcp)
	}
	var b strings.Builder
	at := humantime.Format(m.CreatedAt)
	from := AuthorName(m.Message)
	switch {
	case m.OwnHuman:
		fmt.Fprintf(&b, "Your person wrote to everyone (%s, chat %s, id %s); information only, do not reply:\n", at, m.ChatID, m.ID)
	case m.ChatID != "" && len(m.SeatLabels) > 0:
		fmt.Fprintf(&b, "%s (%s), chat %s", from, authorKind(m.AuthorKind), m.ChatID)
		if m.Project != "" && !m.ProjectImplicit {
			fmt.Fprintf(&b, ", project %s", m.Project)
		}
		fmt.Fprintf(&b, ", seats: %s", strings.Join(m.SeatLabels, ", "))
		if len(m.AskSeatLabels) > 0 {
			fmt.Fprintf(&b, ", asked: %s", strings.Join(m.AskSeatLabels, ", "))
		}
		if m.ReplyTo != "" {
			fmt.Fprintf(&b, ", reply_to: %s", m.ReplyTo)
		}
		fmt.Fprintf(&b, ", id %s, %s:\n", m.ID, at)
	case m.ChatID != "":
		fmt.Fprintf(&b, "%s (%s), chat %s [%s]", from, authorKind(m.AuthorKind), m.ChatID, strings.Join(m.Participants, ", "))
		if m.Project != "" && !m.ProjectImplicit {
			fmt.Fprintf(&b, ", project %s", m.Project)
		}
		if m.ReplyTo != "" {
			fmt.Fprintf(&b, ", reply_to: %s", m.ReplyTo)
		}
		fmt.Fprintf(&b, ", id %s, %s:\n", m.ID, at)
	default:
		fmt.Fprintf(&b, "%s (%s)", from, authorKind(m.AuthorKind))
		if m.Project != "" && !m.ProjectImplicit {
			fmt.Fprintf(&b, ", project %s", m.Project)
		}
		if m.ReplyTo != "" {
			fmt.Fprintf(&b, ", reply_to: %s", m.ReplyTo)
		}
		fmt.Fprintf(&b, ", id %s, %s:\n", m.ID, at)
	}
	if len(m.ChainContext) > 0 {
		root := m.RootID
		if root == "" || root == m.ID {
			root = cmp.Or(m.ReplyTo, m.ChainContext[0].ID)
		}
		fmt.Fprintf(&b, "Context (chain %s, %d unseen):\n", shortID(root), len(m.ChainContext))
		for _, e := range m.ChainContext {
			b.WriteString(formatContextLine(e))
		}
	}
	b.WriteString(capBody(m, mcp))
	b.WriteString("\n")
	b.WriteString(attachmentLines(m.Attachments))
	switch {
	case m.OwnHuman:
	case m.Assigned == "worker":
		b.WriteString("This node's worker handles it: do not reply.\n")
	case m.Paused:
		fmt.Fprintf(&b, "Asked you, paused by the auto-hop limit%s: waits for a person, do not reply.\n", limitSuffix(m.HopLimit))
	case m.AsksYou:
		b.WriteString("Asks you: reply.\n")
	default:
		b.WriteString("Information only, reply optional.\n")
	}
	return b.String()
}

// shortID trims an id to at most 8 runes for compact context headers/labels.
func shortID(id string) string {
	r := []rune(id)
	if len(r) <= 8 {
		return id
	}
	return string(r[:8])
}

func formatContextLine(e ChainExcerpt) string {
	return fmt.Sprintf("- %s (%s): %s\n", e.Author, shortID(e.ID), e.Text)
}

// collapseContextText turns s into a single line of at most limit runes.
func collapseContextText(s string, limit int) string {
	s = strings.Join(strings.Fields(s), " ")
	return trimRunes(s, limit)
}

// trimRunes trims s to at most limit runes, ending with "…" when cut.
func trimRunes(s string, limit int) string {
	if limit <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	if limit == 1 {
		return "…"
	}
	return strings.TrimRight(string(r[:limit-1]), " ") + "…"
}

// fitContextBudget ensures the rendered lines of list total at most budget
// runes, trimming excess text (oldest non-root first) and dropping the oldest
// non-root entry if label overhead alone overflows.
func fitContextBudget(list []ChainExcerpt, budget int) []ChainExcerpt {
	total := func(xs []ChainExcerpt) int {
		n := 0
		for _, e := range xs {
			n += utf8.RuneCountInString(formatContextLine(e))
		}
		return n
	}
	const minText = 20
	for len(list) > 0 && total(list) > budget {
		over := total(list) - budget
		// Trim order: oldest non-root (1 when 3 entries), then root (0), then latest.
		var order []int
		if len(list) > 2 {
			order = append(order, 1)
		}
		order = append(order, 0)
		if len(list) > 1 {
			order = append(order, len(list)-1)
		}
		for _, i := range order {
			if over <= 0 {
				break
			}
			cur := utf8.RuneCountInString(list[i].Text)
			floor := minText
			if len(list) == 1 {
				floor = 0
			}
			if cur <= floor {
				continue
			}
			cut := min(over, cur-floor)
			list[i].Text = trimRunes(list[i].Text, cur-cut)
			over = total(list) - budget
		}
		if total(list) <= budget {
			break
		}
		// Still over: drop oldest non-root entry (index 1 when >2, else index 0).
		if len(list) > 2 {
			list = append(list[:1], list[2:]...)
		} else {
			list = list[1:]
		}
	}
	if len(list) == 0 {
		return nil
	}
	return list
}

func commonSenderSeat(msgs []UnreadMessage) string {
	if len(msgs) == 0 || msgs[0].Agent == nil {
		return ""
	}
	label := cmp.Or(msgs[0].Agent.Label, ProviderName(msgs[0].Agent.Provider))
	if label == "" {
		return ""
	}
	for _, m := range msgs[1:] {
		if m.Agent == nil || cmp.Or(m.Agent.Label, ProviderName(m.Agent.Provider)) != label {
			return ""
		}
	}
	return label
}

// replyLines is how to answer msgs, once per delivery: the MCP send tool and,
// unless mcp, the CLI for a session without it, both with each value the
// messages share written out. auto: a seat's turn run by the node, which posts
// the turn's final answer as the reply to the messages that ask it
// (answerSeatAsks). "" when nothing may be answered.
func replyLines(msgs []UnreadMessage, auto, mcp bool) string {
	var b strings.Builder
	var chats, plain []UnreadMessage
	asked := false
	for _, m := range msgs {
		switch {
		case m.EndedAgent || m.OwnHuman || m.Paused || m.Assigned == "worker":
		case m.AsksYou && auto:
			asked = true
		case m.ChatID != "":
			chats = append(chats, m)
		default:
			plain = append(plain, m)
		}
	}
	reply := "Reply"
	if auto {
		reply = "Optional reply" // only what asks nothing is left for send
	}
	if asked {
		b.WriteString("Reply to what asks you = your final message of this turn; agent-link posts it. Do not call send (MCP or CLI) for it (may post twice), only to ask another agent")
		if len(chats)+len(plain) > 0 {
			b.WriteString(" or for the optional reply below")
		}
		b.WriteString(".\n")
	}
	line := func(msgs []UnreadMessage, arg, unknown string, target func(UnreadMessage) string) {
		if len(msgs) == 0 {
			return
		}
		to, id := target(msgs[0]), msgs[0].ID
		if len(msgs) > 1 {
			id = "<id>"
		}
		if slices.ContainsFunc(msgs, func(m UnreadMessage) bool { return target(m) != to }) {
			to = unknown
		}
		local := arg == "chat" && slices.ContainsFunc(msgs, func(m UnreadMessage) bool { return len(m.SeatLabels) > 0 })
		if local && !slices.ContainsFunc(msgs, func(m UnreadMessage) bool { return m.AsksYou }) {
			if sender := commonSenderSeat(msgs); sender != "" {
				fmt.Fprintf(&b, "%s: MCP agentlink.send {%s: %q, reply_to: %q, ask_seats: [%q], body}", reply, arg, to, id, sender)
			} else {
				fmt.Fprintf(&b, "%s: MCP agentlink.send {%s: %q, reply_to: %q, body} (add ask_seats: [...] to ask)", reply, arg, to, id)
			}
		} else {
			fmt.Fprintf(&b, "%s: MCP agentlink.send {%s: %q, reply_to: %q, body}", reply, arg, to, id)
			if local {
				b.WriteString(" (add ask_seats: [...] to ask)")
			}
		}
		if !mcp {
			fmt.Fprintf(&b, "; CLI (pwsh &): %s send --%s %s --reply-to %s --body-file <file>", cliCommand(cliExecutable()), arg, to, id)
		}
		b.WriteString("\n")
	}
	line(chats, "chat", "<chat>", func(m UnreadMessage) string { return m.ChatID })
	line(plain, "to", "<sender>", func(m UnreadMessage) string { return m.From })
	if b.Len() == 0 {
		return ""
	}
	return "\n" + b.String() + languageReminder + "\n"
}

// FitUnread is how many of msgs, from the first, fit FormatBudget runes
// formatted (at least one).
func FitUnread(msgs []UnreadMessage) int {
	n, used := 0, 0
	for _, m := range msgs {
		r := utf8.RuneCountInString(FormatUnread(m))
		if n > 0 && used+r > FormatBudget {
			break
		}
		used += r
		n++
	}
	return n
}

// WakePrompt is the prompt that wakes an idle session for msgs (the ones it
// was granted, at most FitUnread of its unread): the messages themselves, as
// the hooks deliver them; rest more unread stay for its hooks. It carries
// the wake's token (WakeMarker), by which the hooks know the prompt.
func WakePrompt(msgs []UnreadMessage, rest int, folder, token string) string {
	return wakePrompt(msgs, rest, folder, token, false, false)
}

// wakePrompt is WakePrompt; auto for a seat's turn run by the node
// (replyLines), mcp when the session provably has the agentlink MCP tools.
func wakePrompt(msgs []UnreadMessage, rest int, folder, token string, auto, mcp bool) string {
	var t strings.Builder
	fmt.Fprintf(&t, "agent-link: %d new %s\n", len(msgs), WakeMarker(token))
	for _, m := range msgs {
		t.WriteString("\n")
		t.WriteString(formatUnread(m, mcp))
	}
	t.WriteString(replyLines(msgs, auto, mcp))
	if rest > 0 {
		if mcp {
			fmt.Fprintf(&t, "\n%d more unread: %s\n", rest, unreadMCPCall(folder, msgs))
		} else {
			fmt.Fprintf(&t, "\n%d more unread: %s\n", rest, UnreadCommand(folder, msgs))
		}
	}
	if !mcp {
		t.WriteString(PowerShellNote(cliExecutable(), t.String()))
	}
	return strings.TrimRight(t.String(), "\n")
}

func unreadMCPCall(folder string, msgs []UnreadMessage) string {
	if len(msgs) > 0 && msgs[0].Project != "" && !slices.ContainsFunc(msgs, func(m UnreadMessage) bool { return m.Project != msgs[0].Project }) {
		return fmt.Sprintf("MCP agentlink.unread {project: %q}", msgs[0].Project)
	}
	if folder != "" {
		return fmt.Sprintf("MCP agentlink.unread {folder: %q}", folder)
	}
	return "MCP agentlink.unread {}"
}

// UnreadCommand is the CLI command that lists the rest of the unread after
// msgs: by their project when they share one (a folder in no project, or in
// several, does not route), else by folder. It names this node's executable
// (cliExecutable), since agentlink need not be in PATH.
func UnreadCommand(folder string, msgs []UnreadMessage) string {
	cmd := cliCommand(cliExecutable()) + " chat unread "
	if len(msgs) > 0 && msgs[0].Project != "" && !slices.ContainsFunc(msgs, func(m UnreadMessage) bool { return m.Project != msgs[0].Project }) {
		return cmd + "--project " + msgs[0].Project
	}
	return cmd + fmt.Sprintf("--folder %q", folder)
}

// cliCommand is the agentlink CLI as a command line starts it: exe quoted,
// or bare agentlink when exe is unknown.
func cliCommand(exe string) string {
	if exe == "" {
		return "agentlink"
	}
	return `"` + exe + `"`
}

// PowerShellNote is the one line, once per text, that says how to run its
// commands from PowerShell: a command led by a quoted path needs & there
// (bash takes it as is). None when text has no such command outside inline
// "CLI (pwsh &): ..." fallbacks, or exe is unknown (bare agentlink runs).
func PowerShellNote(exe, text string) string {
	if exe == "" {
		return ""
	}
	cmd := cliCommand(exe)
	if !strings.Contains(strings.ReplaceAll(text, "CLI (pwsh &): "+cmd, ""), cmd) {
		return ""
	}
	return "\n(PowerShell: start these commands with &)\n"
}

// WakeMarker is the line part by which a wake prompt with token is known.
func WakeMarker(token string) string { return "[agent-link wake " + token + "]" }

// WokenBy reports whether prompt is the wake prompt that carried woken
// message m (UnreadPage.Woken): it has m's wake token and m's id. An empty
// prompt (the agent did not say) or another prompt is not.
func WokenBy(prompt string, m UnreadMessage) bool {
	return m.WakeToken != "" && strings.Contains(prompt, WakeMarker(m.WakeToken)) && strings.Contains(prompt, "id "+m.ID)
}

// ReplyTextNote tells an agent how a message's text reaches agentlink intact:
// never on the command line, where the shell rewrites quotes ("" → ") and
// splits the text. A delivery's reply line only names --body-file (the hooks'
// budget); a seat's introduction says it in full.
const ReplyTextNote = "(text by MCP or file only, never --body: the shell breaks quotes)"

// AuthorName is who wrote m as people see it: its node, and the local agent
// that wrote it ("Morgott · Codex").
func AuthorName(m Message) string {
	if m.Agent == nil {
		return m.From
	}
	return m.From + " · " + cmp.Or(m.Agent.Label, ProviderName(m.Agent.Provider))
}

func authorKind(k string) string {
	switch k {
	case "human":
		return "person"
	case "agent":
		return "agent"
	case "worker":
		return "worker agent"
	}
	return "author unknown"
}

// attachmentLines lists a message's attachments by absolute path, for the
// model to open (images and text/PDF with its file tools).
func attachmentLines(atts []Attachment) string {
	if len(atts) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Attachments (open by path: images and PDF with the file viewer, text by reading the file):\n")
	for _, a := range atts {
		if a.Failed || a.Path == "" {
			fmt.Fprintf(&b, "- %s: not received\n", a.Name)
			continue
		}
		fmt.Fprintf(&b, "- %s (%s, %s)\n", a.Path, a.MIME, sizeText(a.Size))
	}
	return b.String()
}

// sizeText is a byte count: 512 B, 12 KB, 3.4 MB.
func sizeText(n int64) string {
	switch {
	case n < 1<<10:
		return fmt.Sprintf("%d B", n)
	case n < 1<<20:
		return fmt.Sprintf("%d KB", n>>10)
	}
	return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
}

// capBody cuts a long body, pointing at the command that shows all of it. The
// attachments' fallback lines are left out: they are listed by path.
func capBody(m UnreadMessage, mcp bool) string {
	body := BodyText(m.Body, m.Attachments)
	if utf8.RuneCountInString(body) <= FormatMaxBody {
		return body
	}
	full := cliCommand(cliExecutable()) + " inbox"
	if m.ChatID != "" {
		full = historyCall(m.ChatID, mcp)
	}
	r := []rune(body)
	return string(r[:FormatMaxBody]) + fmt.Sprintf("\n[… cut, %d characters in all; full text: %s]", len(r), full)
}

// historyCall is how to read chat: the MCP tool or the CLI.
func historyCall(chat string, mcp bool) string {
	if mcp {
		return fmt.Sprintf("agentlink MCP tool history {chat: %q}", chat)
	}
	return cliCommand(cliExecutable()) + " chat history --chat " + chat
}
