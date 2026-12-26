package main

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/UberMorgott/agent-link/internal/node"
)

// classicBatchMsgs are a reply for subagent a1 and a message for the session.
func classicBatchMsgs() []node.UnreadMessage {
	var reply, plain node.UnreadMessage
	reply.ID, reply.From, reply.Body, reply.ChatID, reply.Cursor = "m-1", "peer", "the reply", "c-1", "0001"
	reply.ForAgent, reply.ForAgentType = "a1", "Explore"
	plain.ID, plain.From, plain.Body, plain.ChatID, plain.Cursor = "m-2", "peer", "a plain one", "c-1", "0002"
	return []node.UnreadMessage{reply, plain}
}

// replyLine is how to answer message id of chat c-1, said once per delivery.
func replyLine(id string) string {
	return fmt.Sprintf("\nReply: agentlink MCP tool send {chat: \"c-1\", reply_to: %q, body}; no MCP: \"%s\" send --chat <chat> --reply-to <id> --body-file <file>\n"+
		"To agents: compressed English; to a person: their language.\n", id, selfExe())
}

// batchText is the text of a delivery of the messages forMe kept: the head, each
// message as node.FormatUnread words it, how to answer, and how many are left.
func batchText(kept []node.UnreadMessage, total int, folder, sid string, stop bool) string {
	var t strings.Builder
	if stop {
		t.WriteString("agent-link messages came while you worked. Read them, answer where asked, then finish.\n")
	} else {
		fmt.Fprintf(&t, "agent-link: unread messages for this folder (%d). The chat history keeps them all.\n", total)
	}
	for _, m := range kept {
		t.WriteString("\n")
		t.WriteString(node.FormatUnread(m))
	}
	for _, m := range kept { // the one the run may answer
		if !m.EndedAgent {
			t.WriteString(replyLine(m.ID))
		}
	}
	if rest := total - len(kept); rest > 0 {
		fmt.Fprintf(&t, "\n%d more unread come at the next event. Read now: \"%s\" chat unread --folder %q --after %s ; then mark read: \"%s\" chat ack --ids <id,...> --session %s\n",
			rest, selfExe(), folder, kept[len(kept)-1].Cursor, selfExe(), sid)
	}
	t.WriteString(node.PowerShellNote(selfExe())) // v0.6.85: the CLI by its full path, and how PowerShell runs it
	return strings.TrimRight(t.String(), "\n")
}

// The shell hooks' delivery (collect: forMe, then formatBatch) of a session
// without the in-process module, Codex's too: forMe picks the run's messages
// and marks an ended subagent's reply, and formatBatch words exactly those.
// It must not pick and mark a second time (node.Render does
// that for the module, which sends the page as the node listed it): a live
// subagent's own reply read as an ended one's, an ended one's was headed twice.
func TestClassicBatchOfSubagentReplies(t *testing.T) {
	const folder, sid, total = `C:\work`, "s", 5
	note := node.EndedAgentNote("Explore", "a1")
	for _, c := range []struct {
		name  string
		h     *hookSession
		stop  bool
		ids   []string
		notes int
		total int
	}{
		{name: "a live subagent's own run", h: &hookSession{st: &hookState{}, agent: "a1"}, ids: []string{"m-1"}, total: total - 1},
		{name: "the main run, the subagent ended", h: &hookSession{st: &hookState{}}, ids: []string{"m-1", "m-2"}, notes: 1, total: total},
		{name: "the main run at a Stop, the subagent ended", h: &hookSession{st: &hookState{}}, stop: true, ids: []string{"m-1", "m-2"}, notes: 1, total: total},
	} {
		t.Run(c.name, func(t *testing.T) {
			page := c.h.forMe(node.UnreadPage{Messages: classicBatchMsgs(), Total: total})
			b := formatBatch(page, folder, sid, c.stop, false)
			if want := batchText(page.Messages, c.total, folder, sid, c.stop); b.text != want {
				t.Errorf("the text differs:\n got %q\nwant %q", b.text, want)
			}
			if n := strings.Count(b.text, note); n != c.notes {
				t.Errorf("%q is in the text %d times, want %d:\n%s", note, n, c.notes, b.text)
			}
			// The subagent's own run reads the reply; the main run a pointer.
			if got := strings.Contains(b.text, "\nthe reply\n"); got != (c.notes == 0) {
				t.Errorf("the reply's text shown %v, want %v:\n%s", got, c.notes == 0, b.text)
			}
			if !slices.Equal(b.ids, c.ids) {
				t.Errorf("ids %v, want %v", b.ids, c.ids)
			}
		})
	}
	// The literal text of one case (the message's own
	// lines left to node.FormatUnread, whose date is the machine's zone).
	page := (&hookSession{st: &hookState{}, agent: "a1"}).forMe(node.UnreadPage{Messages: classicBatchMsgs(), Total: total})
	want := "agent-link: unread messages for this folder (4). The chat history keeps them all.\n\n" +
		node.FormatUnread(classicBatchMsgs()[0]) + replyLine("m-1") +
		"\n3 more unread come at the next event. Read now: \"" + selfExe() + "\" chat unread --folder \"C:\\\\work\" --after 0001 ; then mark read: \"" + selfExe() + "\" chat ack --ids <id,...> --session s\n" +
		strings.TrimRight(node.PowerShellNote(selfExe()), "\n")
	if got := formatBatch(page, folder, sid, false, false).text; got != want {
		t.Errorf("a live subagent's own reply:\n got %q\nwant %q", got, want)
	}
}

// selfExe is this test binary, the CLI node.Render names in-process.
func selfExe() string {
	exe, _ := os.Executable()
	return exe
}
