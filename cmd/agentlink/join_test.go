package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// join and leave speak as the real open session of each client, and name a
// subagent as one instead of its root.
func TestJoinNamesItsCaller(t *testing.T) {
	f := newFakeAPI(t)
	cleanAgentEnv(t)
	want := func(what, session, source, agent string) {
		t.Helper()
		if f.join["session_id"] != session || f.join["source"] != source || f.join["agent_id"] != agent {
			t.Fatalf("%s: %+v", what, f.join)
		}
	}
	f.run("join")
	want("a person's shell", "", "", "")

	// Gemini: the call's _meta, else the shell's environment.
	meta := func(id, root string) mcp.Meta {
		return mcp.Meta{"antigravity.google/conversation_id": id, "antigravity.google/root_conversation_id": root}
	}
	cs := mcpClientNamed(t, f.api, "antigravity-client")
	for _, c := range []struct{ id, root, agent string }{{"conv", "conv", ""}, {"conv-sub", "conv", "conv-sub"}} {
		res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "join", Arguments: map[string]any{"topic": "x"}, Meta: meta(c.id, c.root)})
		if err != nil || res.IsError {
			t.Fatalf("join: %+v %v", res, err)
		}
		want("Gemini MCP", c.id, hookAgy, c.agent)
		if f.join["topic"] != "x" || f.join["folder"] != "" || f.join["cwd"] != "" {
			t.Fatalf("Gemini folder %+v", f.join)
		}
		t.Setenv(envAntigravityConversation, c.id)
		t.Setenv(envAntigravityRoot, c.root)
		f.run("leave", "--chat", "c1")
		want("Gemini shell", c.id, hookAgy, c.agent)
	}
	// Its shell is an agent for discuss, also when only the root is known.
	f.run("discuss", "--with", "codex", "--body", "q", "--async")
	if f.discuss["agent"] != true || f.discuss["session_id"] != "conv-sub" || f.discuss["source"] != hookAgy {
		t.Fatalf("Gemini shell discuss %+v", f.discuss)
	}
	t.Setenv(envAntigravityConversation, "")
	f.run("discuss", "--with", "codex", "--body", "q", "--async")
	if f.discuss["agent"] != true || f.discuss["session_id"] != "" {
		t.Fatalf("a shell with a root only %+v", f.discuss)
	}
	t.Setenv(envAntigravityRoot, "")

	t.Setenv(envCodexThread, "thread-1")
	f.run("join", "--folder", ".")
	want("Codex", "thread-1", hookCodex, "")
	if !filepath.IsAbs(f.join["folder"]) {
		t.Fatalf("folder %q", f.join["folder"])
	}
	t.Setenv(envSeat, "seat-1")
	f.run("join")
	if f.join["seat"] != "seat-1" {
		t.Fatalf("a turn of the node %+v", f.join)
	}
	t.Setenv(envSeat, "")
	t.Setenv(envJobID, "job")
	f.run("join")
	want("a worker's job", "", "", "")
}

// invite says who calls like join, and whom it brings in with what.
func TestInviteNamesItsCaller(t *testing.T) {
	f := newFakeAPI(t)
	cleanAgentEnv(t)
	t.Setenv(envCodexThread, "thread-1")
	want := func(what, seat, topic string) {
		t.Helper()
		with, _ := f.invite["with"].([]any)
		if f.invite["session_id"] != "thread-1" || f.invite["source"] != hookCodex || f.invite["seat"] != seat || f.invite["topic"] != topic ||
			f.invite["body"] != "q" || len(with) != 2 || with[0] != "claude" || with[1] != "gemini" {
			t.Fatalf("%s: %+v", what, f.invite)
		}
	}
	f.run("invite", "--with", "claude,gemini", "--body", "q", "--topic", "plan")
	want("shell", "", "plan")
	t.Setenv(envSeat, "seat-1")
	text, isErr := callTool(t, mcpClient(t, f.api), "invite", map[string]any{"with": []string{"claude", "gemini"}, "body": "q", "chat": "c1"})
	if isErr || text != `{"chat":"c1","id":"m1"}` || f.invite["chat"] != "c1" {
		t.Fatalf("tool: %s, %+v", text, f.invite)
	}
	want("tool", "seat-1", "")
}

// A Claude Code subagent's join, by tool or in a shell, carries its stamp.
func TestJoinOfClaudeSubagentStamped(t *testing.T) {
	c := newHookCase(t)
	c.run(hookClaude, evSessionStart)
	c.run(hookClaude, evSubagentStart, `,"agent_id":"a1","agent_type":"Explore"`)
	mcpKey, _ := mcpAskKey("join", []byte(`{"topic":"x"}`))
	for key, call := range map[string]string{
		mcpKey:           `,"tool_name":"mcp__agentlink__join","tool_input":{"topic":"x"}`,
		cliKey("join"):   `,"tool_name":"PowerShell","tool_input":{"command":"agentlink join --topic x"}`,
		cliKey("invite"): `,"tool_name":"Bash","tool_input":{"command":"agentlink invite --with codex --body q"}`,
		cliKey("leave"):  `,"tool_name":"Bash","tool_input":{"command":"agentlink leave"}`,
	} {
		c.run(hookClaude, evPreTool, `,"agent_id":"a1","agent_type":"Explore"`+call)
		if agent, _ := takeAskStamp(c.env.dir, c.sid, key, "", c.now); agent != "a1" {
			t.Fatalf("%s: agent %q", key, agent)
		}
	}
}
