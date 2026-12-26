package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/UberMorgott/agent-link/internal/config"
	"github.com/UberMorgott/agent-link/internal/node"
)

// mcpClient connects an in-memory MCP client to the agentlink MCP server on api.
func mcpClient(t *testing.T, api string) *mcp.ClientSession {
	t.Helper()
	return mcpClientNamed(t, api, "test")
}

// mcpClientNamed is mcpClient whose client names itself name in its
// initialize (clientInfo.name).
func mcpClientNamed(t *testing.T, api, name string) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	ss, err := newMCPTools(config.Config{API: api}, nil).s.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: name, Version: "v0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close(); _ = ss.Wait() })
	return cs
}

// An open stdin pipe must not keep a closed MCP server in Server.Run. On
// Windows, closing os.Stdin itself can block behind the SDK's pending read.
func TestMCPTransportClosesWithOpenStdin(t *testing.T) {
	in, keepOpen, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	output, drain, err := os.Pipe()
	if err != nil {
		_ = in.Close()
		_ = keepOpen.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = keepOpen.Close(); _ = in.Close(); _ = output.Close(); _ = drain.Close() })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
	ss, err := server.Connect(ctx, mcpStdioTransport(in, output), nil)
	if err != nil {
		t.Fatal(err)
	}
	waitDone := make(chan error, 1)
	go func() { waitDone <- ss.Wait() }()
	select {
	case err := <-waitDone:
		t.Fatalf("server closed before cancellation: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	done := make(chan error, 1)
	go func() { done <- ss.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("server stopped with %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("MCP server remained blocked on open stdin")
	}
}

// An MCP server of an old version is never killed by an update: it ends when
// its host disconnects (stdin closes), which ends runMCP's ss.Wait.
func TestMCPServerEndsWhenHostDisconnects(t *testing.T) {
	in, host, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	output, drain, err := os.Pipe()
	if err != nil {
		_ = in.Close()
		_ = host.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = host.Close(); _ = in.Close(); _ = output.Close(); _ = drain.Close() })
	go func() { _, _ = io.Copy(io.Discard, drain) }()
	server := mcp.NewServer(&mcp.Implementation{Name: "test", Version: "v0"}, nil)
	ss, err := server.Connect(t.Context(), mcpStdioTransport(in, output), nil)
	if err != nil {
		t.Fatal(err)
	}
	waitDone := make(chan error, 1)
	go func() { waitDone <- ss.Wait() }()
	_ = host.Close() // the host goes away
	select {
	case err := <-waitDone:
		if err != nil {
			t.Errorf("MCP server ended with %v after its host disconnected", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("MCP server kept running after its host disconnected")
	}
}

// mcpHelperEnv makes this test binary act as `agentlink mcp` for
// TestMCPServesAfterExecutableReplacement.
const mcpHelperEnv = "AGENTLINK_TEST_MCP_HELPER"

func TestMCPHelper(t *testing.T) {
	if os.Getenv(mcpHelperEnv) != "1" {
		t.Skip("run by TestMCPServesAfterExecutableReplacement")
	}
	os.Exit(run([]string{"mcp"}, os.Stdout, os.Stderr))
}

// An update replaces the executable under a running MCP server. The server
// must keep answering: its client (a Claude session, or a subagent that
// cannot restart servers at all) would otherwise lose every agentlink tool.
func TestMCPServesAfterExecutableReplacement(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "[]")
	}))
	t.Cleanup(api.Close)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	exe := filepath.Join(dir, filepath.Base(self))
	data, err := os.ReadFile(filepath.Clean(self))
	if err != nil || os.WriteFile(exe, data, 0o700) != nil {
		t.Fatalf("copy the test binary: %v", err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestMCPHelper$") //nolint:gosec // G204: the test binary itself
	cmd.Env = append(os.Environ(), mcpHelperEnv+"=1", envAPI+"="+strings.TrimPrefix(api.URL, "http://"))
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "v0"}, nil).Connect(t.Context(), &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	if text, isErr := callTool(t, cs, "projects", nil); isErr {
		t.Fatalf("before the update: %s", text)
	}
	// What the self-updater does: park the running file, put a new one in place.
	if err := os.Rename(exe, exe+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, []byte("newer build"), 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second) // longer than any replacement check interval
	if text, isErr := callTool(t, cs, "projects", nil); isErr {
		t.Fatalf("after the update: %s", text)
	}
}

// callTool calls a tool and returns its text and error flag.
func callTool(t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if len(res.Content) != 1 {
		t.Fatalf("%s: content %+v", name, res.Content)
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("%s: content %T", name, res.Content[0])
	}
	return tc.Text, res.IsError
}

// linesToArray turns the CLI's JSON lines into one normalized JSON array.
func linesToArray(t *testing.T, out string) string {
	t.Helper()
	items := []json.RawMessage{}
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		if line != "" {
			items = append(items, json.RawMessage(line))
		}
	}
	return normJSON(t, toJSON(t, items))
}

func toJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func normJSON(t *testing.T, s string) string {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("not JSON: %q", s)
	}
	return toJSON(t, v)
}

// cleanAgentEnv keeps the test's own agent session and job out of the commands.
func cleanAgentEnv(t *testing.T) {
	for _, k := range []string{envClaudeSession, envCodexThread, envCodexSession, envJobID, envChatID, envProjectID, envAPI, envSeat, envMCPClient, envAgyConversation, envAgyRoot, envAntigravityConversation, envAntigravityRoot} {
		t.Setenv(k, "")
	}
	dir := t.TempDir()
	t.Setenv("AppData", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir)
}

// Every tool sends the requests of its CLI command and answers with the same
// JSON (a list as one array); projects is GET /projects.
func TestMCPToolsMatchCLIRequests(t *testing.T) {
	f := newFakeAPI(t)
	cleanAgentEnv(t)
	cs := mcpClient(t, f.api)
	for _, c := range []struct {
		cli  []string
		tool string
		args map[string]any
	}{
		{[]string{"projects"}, "projects", nil},
		{[]string{"members", "--project", "P1"}, "members", map[string]any{"project": "P1"}},
		{[]string{"members"}, "members", nil},
		{[]string{"chat", "list", "--archive", "--legacy", "--project", "P1", "--full"}, "chats", map[string]any{"archive": true, "legacy": true, "project": "P1", "full": true}},
		{[]string{"chat", "list", "--archive", "--legacy", "--project", "P1", "--compact", "--limit", "5", "--cursor", "123|c1"}, "chats", map[string]any{"archive": true, "legacy": true, "project": "P1", "limit": 5, "cursor": "123|c1"}},
		{[]string{"chat", "history", "--chat", "c1", "--before", "9", "--after", "3"}, "history", map[string]any{"chat": "c1", "before_seq": 9, "after_seq": 3}},
		{[]string{"chat", "history", "--chat", "c1"}, "history", map[string]any{"chat": "c1"}},
		{[]string{"chat", "history", "--chat", "c1", "--project", "p2"}, "history", map[string]any{"chat": "c1", "project": "p2"}},
		{[]string{"chat", "ack", "--chat", "c1", "--ids", "m1,m2", "--project", "P1"}, "ack", map[string]any{"chat": "c1", "ids": []string{"m1", "m2"}, "project": "P1"}},
	} {
		f.reqs = nil
		cliOut := f.run(c.cli...)
		cliReqs := f.reqs
		f.reqs = nil
		text, isErr := callTool(t, cs, c.tool, c.args)
		if isErr {
			t.Fatalf("%s: error %s", c.tool, text)
		}
		if !slices.Equal(cliReqs, f.reqs) {
			t.Fatalf("%s: requests %q, CLI %q", c.tool, f.reqs, cliReqs)
		}
		if got, want := normJSON(t, text), linesToArray(t, cliOut); got != want {
			t.Fatalf("%s: %s, CLI %s", c.tool, got, want)
		}
	}
	// unread: the CLI's lines are the page's messages, its last line next and total.
	f.reqs = nil
	cliOut := f.run("chat", "unread", "--limit", "1", "--after", "0-x", "--folder", ".")
	cliReqs := f.reqs
	f.reqs = nil
	text, isErr := callTool(t, cs, "unread", map[string]any{"limit": 1, "after": "0-x", "folder": "."})
	if isErr || len(f.reqs) != 1 || !slices.Equal(cliReqs, []string{strings.Replace(f.reqs[0], "agent=1&", "", 1)}) {
		t.Fatalf("unread: %s, requests %q, CLI %q", text, f.reqs, cliReqs)
	}
	var page node.UnreadPage
	if err := json.Unmarshal([]byte(text), &page); err != nil {
		t.Fatal(err)
	}
	var lines []any
	for _, m := range page.Messages {
		lines = append(lines, m)
	}
	lines = append(lines, map[string]any{"next": page.Next, "total": page.Total})
	if got, want := normJSON(t, toJSON(t, lines)), linesToArray(t, cliOut); got != want || page.Next == "" {
		t.Fatalf("unread %s, CLI %s", got, want)
	}
	// send: the same request body as send --chat.
	f.reqs = nil
	f.run("send", "--chat", "c1", "--body", "hi", "--ask", "b", "--reply-to", "r1")
	cliSend := f.send
	text, isErr = callTool(t, cs, "send", map[string]any{"chat": "c1", "body": "hi", "ask": []string{"b"}, "reply_to": "r1"})
	if isErr || normJSON(t, text) != `{"chat":"","id":"m1"}` || toJSON(t, f.send) != toJSON(t, cliSend) {
		t.Fatalf("send: %s, request %+v, CLI %+v", text, f.send, cliSend)
	}
}

func TestMCPUnreadUsesAgentSession(t *testing.T) {
	f := newFakeAPI(t)
	cleanAgentEnv(t)
	t.Setenv(envClaudeSession, "session-claude")
	cs := mcpClient(t, f.api)
	if text, isErr := callTool(t, cs, "unread", nil); isErr {
		t.Fatalf("unread: %s", text)
	}
	if len(f.reqs) != 1 || !strings.Contains(f.reqs[0], "session=session-claude") || !strings.Contains(f.reqs[0], "agent=1") {
		t.Fatalf("MCP unread was not session-scoped: %q", f.reqs)
	}
}

// Codex names the calling thread in each tools/call's _meta (its MCP servers
// get no CODEX_THREAD_ID); a subagent's call names its own thread, its
// sessionId staying the root's (seen live on codex-cli 0.159.0).
func TestMCPCallSession(t *testing.T) {
	for _, c := range []struct {
		meta map[string]any
		want string
	}{
		{map[string]any{"threadId": "root", "sessionId": "root", "x-codex-turn-metadata": map[string]any{"thread_id": "root"}}, "root"},
		{map[string]any{"threadId": "sub", "sessionId": "root", "x-codex-turn-metadata": map[string]any{"thread_id": "sub", "session_id": "root", "parent_thread_id": "root", "thread_source": "subagent"}}, "sub"},
		{map[string]any{"x-codex-turn-metadata": map[string]any{"thread_id": "t1"}}, "t1"},
		{map[string]any{"progressToken": 1}, ""},
		{nil, ""},
		{map[string]any{"threadId": 7}, ""},
		{map[string]any{"threadId": "a b"}, ""},
		{map[string]any{"threadId": strings.Repeat("x", 129)}, ""},
	} {
		if got := mcpCallSession(c.meta); got != c.want {
			t.Errorf("mcpCallSession(%v) = %q, want %q", c.meta, got, c.want)
		}
	}
}

// The thread a Codex tool call names is the session of its send, unread and
// ack; inside a worker's job there is none, as for the CLI.
func TestMCPCodexCallMetaIsSession(t *testing.T) {
	f := newFakeAPI(t)
	cleanAgentEnv(t)
	cs := mcpClient(t, f.api)
	call := func(name string, args map[string]any) {
		t.Helper()
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args,
			Meta: mcp.Meta{"threadId": "thread-sub", "sessionId": "thread-root"}})
		if err != nil || res.IsError {
			t.Fatalf("%s: %v %+v", name, err, res)
		}
	}
	call("send", map[string]any{"chat": "c1", "body": "hi"})
	if f.send.SessionID != "thread-sub" {
		t.Fatalf("send session %q, want the calling thread", f.send.SessionID)
	}
	f.reqs = nil
	call("unread", nil)
	if len(f.reqs) != 1 || !strings.Contains(f.reqs[0], "session=thread-sub") {
		t.Fatalf("unread requests %q", f.reqs)
	}
	// The thread the call names wins over a session argument.
	f.reqs = nil
	call("unread", map[string]any{"session": "thread-arg"})
	if len(f.reqs) != 1 || !strings.Contains(f.reqs[0], "session=thread-sub") {
		t.Fatalf("unread requests %q", f.reqs)
	}
	t.Setenv(envJobID, "job-1")
	call("send", map[string]any{"chat": "c1", "body": "hi"})
	if f.send.SessionID != "" {
		t.Fatalf("a job's send named session %q", f.send.SessionID)
	}
}

// A client whose tool calls name no thread (no _meta.threadId) would list
// without taking, and a pointer wake would repeat until needs_human for
// messages the agent read: the pointer's prompt names the session, and
// `unread` asks as it (node.PointerPrompt). No session at all stays a plain
// listing; a worker's job is none.
func TestMCPUnreadSessionArgument(t *testing.T) {
	f := newFakeAPI(t)
	cleanAgentEnv(t)
	cs := mcpClient(t, f.api)
	for _, c := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"session": "019f-thread"}, "session=019f-thread"},
		{nil, ""},
		{map[string]any{"session": "a b"}, ""},
	} {
		f.reqs = nil
		if text, isErr := callTool(t, cs, "unread", c.args); isErr {
			t.Fatalf("unread %v: %s", c.args, text)
		}
		if len(f.reqs) != 1 || !strings.Contains(f.reqs[0], "agent=1") || strings.Contains(f.reqs[0], "session=") != (c.want != "") || !strings.Contains(f.reqs[0], c.want) {
			t.Fatalf("unread %v asked %q, want %q", c.args, f.reqs, c.want)
		}
	}
	// A Codex process that knows its thread from its environment (an older
	// build) still takes the id the pointer names.
	t.Setenv(envCodexThread, "thread-env")
	f.reqs = nil
	if text, isErr := callTool(t, cs, "unread", map[string]any{"session": "019f-thread"}); isErr || len(f.reqs) != 1 || !strings.Contains(f.reqs[0], "session=019f-thread") {
		t.Fatalf("a Codex thread's unread: %s %q", text, f.reqs)
	}
	// Without the argument (a server of an older install refused it, and the
	// prompt says to call again without): the thread that server's call named
	// in its _meta, handed on as CODEX_THREAD_ID (delegateMCP), still asks.
	f.reqs = nil
	if text, isErr := callTool(t, cs, "unread", nil); isErr || len(f.reqs) != 1 || !strings.Contains(f.reqs[0], "session=thread-env") {
		t.Fatalf("a handed-on Codex thread's unread without the argument: %s %q", text, f.reqs)
	}
	t.Setenv(envCodexThread, "")
	// A Claude Code session is no thread a pointer wakes: the argument cannot
	// make its listing another session's delivery (a queue session's own
	// listing reads what it returns), it stays its own.
	t.Setenv(envClaudeSession, "session-claude")
	f.reqs = nil
	if text, isErr := callTool(t, cs, "unread", map[string]any{"session": "019f-thread"}); isErr || len(f.reqs) != 1 ||
		!strings.Contains(f.reqs[0], "session=session-claude") || strings.Contains(f.reqs[0], "019f-thread") {
		t.Fatalf("a Claude session's unread asked as another session: %s %q", text, f.reqs)
	}
	// Whose the server is, its client says (initialize's clientInfo), not an
	// inherited variable: a Codex server started from inside a Claude Code
	// session carries that session's id in its environment and names no thread
	// in its calls. The pointer's argument is honoured, and without one the
	// Claude session is not its own.
	codex := mcpClientNamed(t, f.api, "codex-mcp-client")
	f.reqs = nil
	if text, isErr := callTool(t, codex, "unread", map[string]any{"session": "019f-thread"}); isErr || len(f.reqs) != 1 ||
		!strings.Contains(f.reqs[0], "session=019f-thread") || strings.Contains(f.reqs[0], "session-claude") {
		t.Fatalf("a Codex client's unread with a stray Claude session id: %s %q", text, f.reqs)
	}
	f.reqs = nil
	if text, isErr := callTool(t, codex, "unread", nil); isErr || len(f.reqs) != 1 || strings.Contains(f.reqs[0], "session=") {
		t.Fatalf("a Codex client's unread spoke as the inherited Claude session: %s %q", text, f.reqs)
	}
	// The executable a call is handed to (delegateMCP) hears it by its
	// environment.
	t.Setenv(envMCPClient, hookCodex)
	if got := unreadSession(context.Background(), "019f-thread"); got != "019f-thread" {
		t.Fatalf("a handed-on Codex call asked as %q", got)
	}
	t.Setenv(envMCPClient, "")
	// A Claude Code client: the argument is ignored, with its session id and
	// without one (a stray Codex thread id is not its session either).
	claude := mcpClientNamed(t, f.api, "claude-code")
	f.reqs = nil
	if text, isErr := callTool(t, claude, "unread", map[string]any{"session": "019f-thread"}); isErr || len(f.reqs) != 1 ||
		!strings.Contains(f.reqs[0], "session=session-claude") || strings.Contains(f.reqs[0], "019f-thread") {
		t.Fatalf("a Claude client's unread asked as another session: %s %q", text, f.reqs)
	}
	t.Setenv(envClaudeSession, "")
	t.Setenv(envCodexThread, "thread-stray")
	f.reqs = nil
	if text, isErr := callTool(t, claude, "unread", map[string]any{"session": "019f-thread"}); isErr || len(f.reqs) != 1 || strings.Contains(f.reqs[0], "session=") {
		t.Fatalf("a Claude client's unread without a session id: %s %q", text, f.reqs)
	}
	t.Setenv(envCodexThread, "")
	t.Setenv(envJobID, "job-1")
	f.reqs = nil
	if text, isErr := callTool(t, cs, "unread", map[string]any{"session": "019f-thread"}); isErr || len(f.reqs) != 1 || strings.Contains(f.reqs[0], "session=") {
		t.Fatalf("a job's unread: %s %q", text, f.reqs)
	}
	// The prompt's own words name the argument and its value.
	if p := node.PointerPrompt("019f-thread", "p-0123456789abcdef", ""); !strings.Contains(p, `session: "019f-thread"`) || !strings.Contains(p, "again without arguments") {
		t.Fatalf("the pointer names no session argument: %s", p)
	}
}

// send takes exactly one of chat, to and new_chat_with, and a body; nothing
// reaches the API otherwise.
func TestMCPSendRoutingModes(t *testing.T) {
	f := newFakeAPI(t)
	cleanAgentEnv(t)
	cs := mcpClient(t, f.api)
	for _, args := range []map[string]any{
		{"body": "hi"},
		{"body": "hi", "chat": "c1", "to": "b"},
		{"body": "hi", "chat": "c1", "new_chat_with": []string{"b"}},
		{"body": "hi", "to": "b", "new_chat_with": []string{"b"}},
		{"body": "hi", "chat": "c1", "to": "b", "new_chat_with": []string{"b"}},
	} {
		text, isErr := callTool(t, cs, "send", args)
		if !isErr || !strings.Contains(text, "exactly one of chat, to, new_chat_with") {
			t.Fatalf("send %v: %q, error %v", args, text, isErr)
		}
	}
	if text, isErr := callTool(t, cs, "send", map[string]any{"chat": "c1", "body": ""}); !isErr || !strings.Contains(text, "body is required") {
		t.Fatalf("send without body: %q", text)
	}
	if len(f.reqs) != 0 {
		t.Fatalf("requests %q", f.reqs)
	}
	for _, c := range []struct {
		args map[string]any
		reqs []string
		send node.SendRequest
	}{
		{map[string]any{"body": "hi", "to": "b"}, []string{"POST /send"}, node.SendRequest{To: "b"}},
		{map[string]any{"body": "hi", "new_chat_with": []string{"b", "c"}}, []string{"POST /chats?cwd=", "POST /send"}, node.SendRequest{ChatID: "c1"}},
	} {
		f.reqs = nil
		if text, isErr := callTool(t, cs, "send", c.args); isErr {
			t.Fatalf("send %v: %s", c.args, text)
		}
		if len(f.reqs) != len(c.reqs) || f.send.To != c.send.To || f.send.ChatID != c.send.ChatID || f.send.Body != "hi" {
			t.Fatalf("send %v: requests %q, request %+v", c.args, f.reqs, f.send)
		}
		for i, r := range c.reqs {
			if !strings.HasPrefix(f.reqs[i], r) {
				t.Fatalf("send %v: requests %q", c.args, f.reqs)
			}
		}
	}
	// Attachments alone make a message; relative paths go as absolute ones.
	text, isErr := callTool(t, cs, "send", map[string]any{"chat": "c1", "attachments": []string{"pic.png"}})
	want, _ := filepath.Abs("pic.png")
	if isErr || len(f.send.Files) != 1 || f.send.Files[0] != want {
		t.Fatalf("send attachments: %s, request %+v", text, f.send)
	}
}

// The session of ack and send defaults to the agent's own: Claude's, Codex's
// thread, else Codex's session id.
func TestMCPSessionFromEnv(t *testing.T) {
	f := newFakeAPI(t)
	cleanAgentEnv(t)
	cs := mcpClient(t, f.api)
	t.Setenv(envCodexSession, "codex-s")
	callTool(t, cs, "send", map[string]any{"to": "b", "body": "hi"})
	if f.send.SessionID != "codex-s" {
		t.Fatalf("send session %q", f.send.SessionID)
	}
	t.Setenv(envClaudeSession, "claude-s")
	callTool(t, cs, "send", map[string]any{"to": "b", "body": "hi"})
	if f.send.SessionID != "claude-s" {
		t.Fatalf("send session %q", f.send.SessionID)
	}
}

// Against two real nodes the tools answer as the CLI does, unread marks
// nothing read, ack does, and an API error comes back verbatim.
func TestMCPParityRealNode(t *testing.T) {
	cleanAgentEnv(t)
	lnA, lnB := listenMCP(t), listenMCP(t)
	a := startMCPNode(t, "a", lnA, "b", lnB)
	b := startMCPNode(t, "b", lnB, "a", lnA)
	api := strings.TrimPrefix(a.api.URL, "http://")
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"node":"a","listen":"127.0.0.1:0","api":"`+api+`","data_dir":"`+
		filepath.ToSlash(t.TempDir())+`","secret_env":"X"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cli := func(args ...string) string {
		t.Helper()
		var out, errw bytes.Buffer
		if code := run(append(args, "--config", cfgPath), &out, &errw); code != 0 {
			t.Fatalf("%v: code %d, stderr %s", args, code, errw.String())
		}
		return out.String()
	}
	cs := mcpClient(t, api)

	var chat node.ChatInfo
	var err error
	waitFor(t, "chat", func() bool { chat, err = b.n.CreateChat([]string{"a"}, ""); return err == nil })
	var sent []string
	for _, body := range []string{"one", "two", "three"} {
		m, err := b.n.SendChat(node.ChatSend{ChatID: chat.ID, Body: body, Ask: []string{"a"}})
		if err != nil {
			t.Fatal(err)
		}
		sent = append(sent, m.ID)
	}
	unreadText := func() string {
		text, isErr := callTool(t, cs, "unread", nil)
		if isErr {
			t.Fatal(text)
		}
		return text
	}
	waitFor(t, "unread on a", func() bool { return strings.Contains(unreadText(), sent[2]) })

	parity := func(tool string, args map[string]any, cliArgs ...string) {
		t.Helper()
		var got, want string
		for range 5 { // a member's seen time may move between the two calls
			text, isErr := callTool(t, cs, tool, args)
			if isErr {
				t.Fatalf("%s: %s", tool, text)
			}
			if got, want = normJSON(t, text), linesToArray(t, cli(cliArgs...)); got == want {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("%s: %s, CLI %s", tool, got, want)
	}
	parity("members", nil, "members")
	parity("chats", map[string]any{"full": true}, "chat", "list")
	parity("chats", map[string]any{"archive": true, "full": true}, "chat", "list", "--archive")
	// Compact chats default matches CLI --compact (paginated object vs JSON lines).
	text, isErr := callTool(t, cs, "chats", nil)
	var chatPage node.ChatPage[node.CompactChat]
	if isErr || json.Unmarshal([]byte(text), &chatPage) != nil || len(chatPage.Chats) != 1 || chatPage.Total != 1 {
		t.Fatalf("compact chats: %s", text)
	}
	if got, want := normJSON(t, toJSON(t, chatPage.Chats)), linesToArray(t, cli("chat", "list", "--compact")); got != want {
		t.Fatalf("compact chats %s, CLI %s", got, want)
	}
	parity("history", map[string]any{"chat": chat.ID}, "chat", "history", "--chat", chat.ID)
	parity("history", map[string]any{"chat": chat.ID, "after_seq": 1, "limit": 1}, "chat", "history", "--chat", chat.ID, "--after", "1", "--limit", "1")

	// unread: the CLI's lines are the messages; reading marks nothing read.
	before := unreadText()
	var page node.UnreadPage
	if err := json.Unmarshal([]byte(before), &page); err != nil || len(page.Messages) != 3 || page.Total != 3 {
		t.Fatalf("unread %s", before)
	}
	if got, want := normJSON(t, toJSON(t, page.Messages)), linesToArray(t, cli("chat", "unread")); got != want {
		t.Fatalf("unread %s, CLI %s", got, want)
	}
	if after := unreadText(); after != before {
		t.Fatalf("unread changed: %s, then %s", before, after)
	}

	// ack: CLI and tool each mark one message read, with the same answer.
	cliAck := linesToArray(t, cli("chat", "ack", "--chat", chat.ID, "--ids", sent[0]))
	text, isErr = callTool(t, cs, "ack", map[string]any{"chat": chat.ID, "ids": []string{sent[1]}})
	if isErr || strings.ReplaceAll(normJSON(t, text), sent[1], "ID") != strings.ReplaceAll(cliAck, sent[0], "ID") {
		t.Fatalf("ack %s, CLI %s", text, cliAck)
	}
	if err := json.Unmarshal([]byte(unreadText()), &page); err != nil || len(page.Messages) != 1 || page.Messages[0].ID != sent[2] {
		t.Fatalf("unread after ack %+v", page)
	}

	// send into the chat: {id, chat}, and the message is in its history.
	text, isErr = callTool(t, cs, "send", map[string]any{"chat": chat.ID, "body": "reply from mcp"})
	var res map[string]string
	if err := json.Unmarshal([]byte(text), &res); isErr || err != nil || res["chat"] != chat.ID || res["id"] == "" {
		t.Fatalf("send %s", text)
	}
	if h := cli("chat", "history", "--chat", chat.ID); !strings.Contains(h, res["id"]) || !strings.Contains(h, "reply from mcp") {
		t.Fatalf("history after send %s", h)
	}

	// An API error is the API's message, verbatim.
	var errw bytes.Buffer
	if code := run([]string{"chat", "history", "--chat", "nope", "--config", cfgPath}, &bytes.Buffer{}, &errw); code != 1 {
		t.Fatalf("CLI history of an unknown chat: code %d", code)
	}
	text, isErr = callTool(t, cs, "history", map[string]any{"chat": "nope"})
	if !isErr || text == "" || !strings.HasSuffix(strings.TrimSpace(errw.String()), ": "+text) {
		t.Fatalf("history error %q, CLI %q", text, errw.String())
	}
}

type mcpNode struct {
	n   *node.Node
	api *httptest.Server
}

func listenMCP(t *testing.T) net.Listener {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

// startMCPNode runs a real node with its control API on a test server.
func startMCPNode(t *testing.T, name string, ln net.Listener, peer string, peerLn net.Listener) *mcpNode {
	t.Helper()
	cfg := config.Config{
		Node: name, Listen: ln.Addr().String(), API: "127.0.0.1:0", DataDir: t.TempDir(), SecretEnv: "UNUSED",
		Peers: []config.Peer{{Name: peer, Addr: peerLn.Addr().String()}},
	}
	n, err := node.New(cfg, []byte("test-secret-0123456789abcdef"), nil)
	if err != nil {
		t.Fatal(err)
	}
	e := &mcpNode{n: n, api: httptest.NewServer(n.APIHandler())}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { n.Run(ctx, ln) })
	t.Cleanup(func() { cancel(); wg.Wait(); e.api.Close() })
	return e
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// discuss answers compactly by default: the reply's text, who wrote it with
// what model and effort, and the IDs; full is the whole result, as the CLI's.
func TestMCPDiscussCompact(t *testing.T) {
	f := newFakeAPI(t)
	cleanAgentEnv(t)
	cs := mcpClient(t, f.api)
	text, isErr := callTool(t, cs, "discuss", map[string]any{"with": "codex", "body": "q"})
	want := `{"chat":"c1","effort":"medium","from":"Codex","id":"m1","model":"gpt-6.1-sol","reply":"answer","reply_id":"m2"}`
	if isErr || normJSON(t, text) != want {
		t.Fatalf("compact: %s", text)
	}
	cliOut := f.run("discuss", "--with", "codex", "--body", "q", "--compact")
	if normJSON(t, cliOut) != want {
		t.Fatalf("CLI --compact: %s", cliOut)
	}
	text, isErr = callTool(t, cs, "discuss", map[string]any{"with": "codex", "body": "q", "full": true})
	cliOut = f.run("discuss", "--with", "codex", "--body", "q")
	if isErr || normJSON(t, text) != normJSON(t, cliOut) || !strings.Contains(text, `"project":"p1"`) {
		t.Fatalf("full: %s, CLI %s", text, cliOut)
	}
	// Status only when there is no reply yet. The node's wait timed out and
	// abandoned the question itself (node.AbandonAsk): the tool sends nothing
	// more, as the CLI.
	f.reqs = nil
	text, _ = callTool(t, cs, "discuss", map[string]any{"with": "codex", "body": "q", "timeout": "20ms"})
	if normJSON(t, text) != `{"chat":"c1","id":"m1","timed_out":true}` {
		t.Fatalf("timed out: %s", text)
	}
	if len(f.reqs) != 2 || f.reqs[0] != "POST /discuss" || !strings.HasPrefix(f.reqs[1], "GET /discuss/reply?") ||
		!strings.Contains(f.reqs[1], "timeout=20ms") {
		t.Fatalf("timed-out discuss tool requests: %q", f.reqs)
	}
}

func TestExplicitDiscussionClients(t *testing.T) {
	f := newFakeAPI(t)
	cs := mcpClient(t, f.api)
	f.run("discuss", "--with", "codex", "--body", "first question", "--async", "--until-done")
	if len(f.reqs) != 1 || f.reqs[0] != "POST /discuss/until-done" || f.discuss["until_done"] != true {
		t.Fatalf("CLI created %v, %v", f.reqs, f.discuss)
	}
	f.reqs = nil
	_, isErr := callTool(t, cs, "discuss", map[string]any{"with": "codex", "body": "first question", "async": true, "until_done": true})
	if isErr || len(f.reqs) != 1 || f.reqs[0] != "POST /discuss/until-done" || f.discuss["until_done"] != true {
		t.Fatalf("MCP created %v, %v", f.reqs, f.discuss)
	}
	f.reqs = nil
	got, isErr := callTool(t, cs, "finish_discussion", map[string]any{"chat": "c1"})
	cli := f.run("discuss", "finish", "--chat", "c1")
	if isErr || normJSON(t, got) != `{"finished":true}` || normJSON(t, cli) != normJSON(t, got) ||
		!slices.Equal(f.reqs, []string{"POST /discuss/finish", "POST /discuss/finish"}) {
		t.Fatalf("finish: MCP %q, CLI %q, calls %v", got, cli, f.reqs)
	}
}

// An MCP tool error shows the API's human message, never only its code.
func TestAPIErrorTextShowsMessage(t *testing.T) {
	for body, want := range map[string]string{
		`{"error":"Укажите полный путь к существующей папке или оставьте поле пустым.","code":"dir"}`: "Укажите полный путь к существующей папке или оставьте поле пустым. (dir)",
		`{"error":"chat is required"}`: "chat is required",
		`plain text`:                   "plain text",
	} {
		if got := apiErrorText(body); got != want {
			t.Errorf("apiErrorText(%s) = %q, want %q", body, got, want)
		}
	}
}

// A Gemini (agy) tool call names its conversation and its root in _meta: it
// speaks as the conversation, of provider agy, and never as its root, as a
// Codex thread or as a session its server's environment inherited.
func TestMCPGeminiCallMeta(t *testing.T) {
	f := newFakeAPI(t)
	cleanAgentEnv(t)
	t.Setenv(envClaudeSession, "session-claude")
	t.Setenv(envCodexThread, "thread-env")
	cs := mcpClientNamed(t, f.api, "antigravity-client")
	call := func(name string, args map[string]any, meta mcp.Meta) (string, bool) {
		t.Helper()
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args, Meta: meta})
		if err != nil {
			t.Fatal(err)
		}
		text, _ := res.Content[0].(*mcp.TextContent)
		return text.Text, res.IsError
	}
	sub := mcp.Meta{"antigravity.google/conversation_id": "conv-sub", "antigravity.google/root_conversation_id": "conv-root"}
	ask := map[string]any{"with": "gemini", "body": "q", "async": true, "folder": t.TempDir()}
	if text, isErr := call("discuss", ask, sub); isErr {
		t.Fatal(text)
	}
	if f.discuss["provider"] != "agy" || f.discuss["source"] != "agy" || f.discuss["session_id"] != "conv-sub" || f.discuss["agent_id"] != "" || f.discuss["agent"] != true {
		t.Fatalf("discuss %+v", f.discuss)
	}
	call("send", map[string]any{"chat": "c1", "body": "hi"}, sub)
	if f.send.SessionID != "conv-sub" || f.send.Folder != "" {
		t.Fatalf("send %+v", f.send)
	}
	f.reqs = nil
	call("unread", map[string]any{"session": "thread-other"}, sub)
	if len(f.reqs) != 1 || !strings.Contains(f.reqs[0], "session=conv-sub") {
		t.Fatalf("unread %q", f.reqs)
	}
	// Without an id: an agent of no session, never the inherited ones.
	if text, isErr := call("discuss", ask, nil); isErr {
		t.Fatal(text)
	}
	if f.discuss["session_id"] != "" || f.discuss["source"] != "" || f.discuss["agent"] != true {
		t.Fatalf("discuss without an id %+v", f.discuss)
	}
	// Its server runs in its plugin's folder, no project: the node resolves the
	// calling conversation's folder, and a call without one must name it.
	bare := map[string]any{"with": "codex", "body": "q", "async": true}
	if text, isErr := call("discuss", bare, sub); isErr || f.discuss["folder"] != "" || f.discuss["session_id"] != "conv-sub" {
		t.Fatalf("discuss without a folder: %q %v %+v", text, isErr, f.discuss)
	}
	f.reqs = nil
	if text, isErr := call("discuss", bare, nil); !isErr || !strings.Contains(text, "folder is required") || len(f.reqs) != 0 {
		t.Fatalf("discuss without a folder or an id: %q %v %q", text, isErr, f.reqs)
	}
	// Both ids stay apart, also in the executable the call is handed to.
	want := agyCall{Conversation: "conv-sub", Root: "conv-root"}
	if got := agyCaller(withAgyCall(t.Context(), mcpAgyCall(sub))); got != want {
		t.Fatalf("caller %+v", got)
	}
	t.Setenv(envMCPClient, hookAgy)
	t.Setenv(envAgyConversation, want.Conversation)
	t.Setenv(envAgyRoot, want.Root)
	if id, client := agentSessionCtx(t.Context()); agyCaller(t.Context()) != want || id != "conv-sub" || client != hookAgy {
		t.Fatalf("handed-on caller %+v, session %s of %s", agyCaller(t.Context()), id, client)
	}
}

// A tool call of a client that names no session is an agent's; the same
// command typed by a person stays a person's.
func TestDiscussCallerWithoutSession(t *testing.T) {
	f := newFakeAPI(t)
	cleanAgentEnv(t)
	if text, isErr := callTool(t, mcpClient(t, f.api), "discuss", map[string]any{"with": "claude", "body": "q", "async": true}); isErr || f.discuss["agent"] != true {
		t.Fatalf("MCP: %s %+v", text, f.discuss)
	}
	f.run("discuss", "--with", "gemini", "--body", "q", "--async")
	if _, ok := f.discuss["agent"]; ok || f.discuss["provider"] != "agy" {
		t.Fatalf("CLI: %+v", f.discuss)
	}
	var out, errOut bytes.Buffer
	if code := run([]string{"discuss", "--with", "gpt", "--body", "q", "--config", f.cfg}, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "claude, codex or gemini") {
		t.Fatalf("unknown agent: %d %s", code, errOut.String())
	}
}
