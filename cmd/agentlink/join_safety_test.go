package main

import (
	"bytes"
	"io"
	"strconv"
	"strings"
	"testing"
)

// shortWriter takes half of what it is given and reports no error.
type shortWriter struct{}

func (shortWriter) Write(p []byte) (int, error) { return len(p) / 2, nil }

// Output the agent did not get whole acknowledges nothing, for every client and
// delivering event; the next event delivers it.
func TestHookLostOutputAcksNothing(t *testing.T) {
	for _, w := range []io.Writer{failWriter{}, shortWriter{}} {
		for client, events := range map[string][]string{
			hookClaude: {evSessionStart, evPrompt, evPostTool, evStop},
			hookCodex:  {evSessionStart, evPrompt, evPostTool, evStop},
			hookAgy:    {"PreInvocation", evStop},
		} {
			for _, event := range events {
				c := newAgyCase(t)
				run := func(w io.Writer) error {
					if client == hookAgy {
						return agyHookRun(strings.NewReader(`{"conversationId":"s-1","hookEventName":"`+event+`","cwd":`+strconv.Quote(c.folder)+`}`), w, c.env)
					}
					return hookRun(client, event, strings.NewReader(c.input(event)), w, c.env)
				}
				if err := run(io.Discard); err != nil {
					t.Fatal(err)
				}
				c.f.add(chatMsg("chat-1", "KPECTIK", "human", "first", true))
				if err := run(w); err == nil || len(c.f.ackedIDs()) != 0 {
					t.Errorf("%s %s %T: %v, acked %v", client, event, w, err, c.f.ackedIDs())
				}
				var out bytes.Buffer
				if err := run(&out); err != nil || !strings.Contains(out.String(), "first") || len(c.f.ackedIDs()) != 1 {
					t.Errorf("%s %s again: %v %q, acked %v", client, event, err, out.String(), c.f.ackedIDs())
				}
			}
		}
	}
}

// A worker's job asks as an agent; a person's own shell stays a person.
func TestDiscussFromJobIsAgent(t *testing.T) {
	f := newFakeAPI(t)
	cleanAgentEnv(t)
	f.run("discuss", "--with", "codex", "--body", "q", "--async")
	if f.discuss["agent"] == true {
		t.Fatalf("a person's shell: %+v", f.discuss)
	}
	t.Setenv(envJobID, "job")
	f.run("discuss", "--with", "codex", "--body", "q", "--async")
	if f.discuss["agent"] != true || f.discuss["session_id"] != "" {
		t.Fatalf("a job's discuss: %+v", f.discuss)
	}
}

// A shell whose environment names sessions of several agents joins as the one
// whose process runs it; when nothing proves which, it joins as none.
func TestJoinInheritedSession(t *testing.T) {
	f := newFakeAPI(t)
	cleanAgentEnv(t)
	t.Setenv(envClaudeSession, "claude-1")
	t.Setenv(envAntigravityConversation, "conv")
	t.Setenv(envAntigravityRoot, "conv")
	old := callingAgent
	t.Cleanup(func() { callingAgent = old })
	for client, session := range map[string]string{hookAgy: "conv", hookClaude: "claude-1"} {
		callingAgent = func() string { return client }
		f.join = nil
		for _, verb := range []string{"join", "leave"} {
			f.run(verb)
			if f.join["session_id"] != session || f.join["source"] != client {
				t.Fatalf("%s from %s: %+v", verb, client, f.join)
			}
		}
		f.run("discuss", "--with", "codex", "--body", "q", "--async")
		if f.discuss["session_id"] != session || f.discuss["source"] != client {
			t.Fatalf("discuss from %s: %+v", client, f.discuss)
		}
	}
	for _, client := range []string{"", hookCodex} { // none found, or one the environment does not name
		callingAgent = func() string { return client }
		for _, verb := range []string{"join", "leave"} {
			f.join = nil
			var out, errw bytes.Buffer
			if code := run([]string{verb, "--config", f.cfg}, &out, &errw); code == 0 || f.join != nil || !strings.Contains(errw.String(), "claude, agy") {
				t.Fatalf("%s as %+v: %d %s", verb, f.join, code, errw.String())
			}
		}
	}
}

// A subagent's ack, by tool or in a shell, names it: it is not its session's.
func TestAckOfClaudeSubagentStamped(t *testing.T) {
	c := newHookCase(t)
	c.run(hookClaude, evSessionStart)
	mcpKey, _ := mcpAskKey("ack", []byte(`{"ids":["m1"]}`))
	for key, call := range map[string]string{
		mcpKey:        `,"tool_name":"mcp__agentlink__ack","tool_input":{"ids":["m1"]}`,
		cliKey("ack"): `,"tool_name":"PowerShell","tool_input":{"command":"agentlink chat ack --ids m1 --session s-1"}`,
	} {
		c.run(hookClaude, evPreTool, `,"agent_id":"a1","agent_type":"Explore"`+call)
		if agent, _ := takeAskStamp(c.env.dir, c.sid, key, "", c.now); agent != "a1" {
			t.Fatalf("%s: agent %q", key, agent)
		}
	}
}
