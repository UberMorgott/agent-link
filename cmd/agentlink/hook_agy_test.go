package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/UberMorgott/agent-link/internal/node"
)

func newAgyCase(t *testing.T, args ...string) *hookCase {
	t.Helper()
	t.Setenv(envSeat, "")
	t.Setenv(envHerdrTerminal, "t2k")
	old := agyProcess
	agyProcess = func() (int, []string) { return 42, append([]string{"agy"}, args...) }
	t.Cleanup(func() { agyProcess = old })
	return newHookCase(t)
}

func (c *hookCase) agy(event string, extra ...string) string {
	c.t.Helper()
	c.now = c.now.Add(time.Second)
	in := `{"conversationId":"s-1","rootConversationId":"s-1","modelName":"gemini-4-neon-high","hookEventName":"` + event + `","cwd":` + strconv.Quote(c.folder) + strings.Join(extra, "") + `}`
	var out bytes.Buffer
	if err := agyHookRun(strings.NewReader(in), &out, c.env); err != nil {
		c.t.Fatalf("hook agy %s: %v", event, err)
	}
	return out.String()
}

// Messages come as a user message before the next model request, with the MCP
// way to answer, and are acknowledged once; Stop goes on only for a question.
func TestAgyHookDelivers(t *testing.T) {
	c := newAgyCase(t)
	if out := c.agy(evSessionStart); out != "" {
		t.Fatalf("SessionStart wrote %q", out)
	}
	if s := c.f.sessions["s-1"]; s.Provider != node.ProviderAgy || s.Model != "gemini-4-neon-high" || s.Terminal != "t2k" || s.TerminalPID != 42 || s.Wake != node.WakeNextEvent {
		t.Fatalf("registered %+v", s)
	}
	m := chatMsg("chat-1", "KPECTIK", "human", "first", true)
	m.Project = "LOC"
	c.f.add(m)
	var got struct {
		InjectSteps []struct {
			UserMessage string `json:"userMessage"`
		} `json:"injectSteps"`
	}
	out := c.agy("PreInvocation")
	if err := json.Unmarshal([]byte(out), &got); err != nil || len(got.InjectSteps) != 1 {
		t.Fatalf("%q: %v", out, err)
	}
	for _, want := range []string{"first", `chat: "chat-1"`, `reply_to: "m1", body`} {
		if !strings.Contains(got.InjectSteps[0].UserMessage, want) {
			t.Fatalf("no %s in %s", want, got.InjectSteps[0].UserMessage)
		}
	}
	if len(c.f.ackedIDs()) != 1 || c.agy("PreInvocation") != "" {
		t.Fatal("not delivered exactly once")
	}
	c.f.add(chatMsg("chat-1", "KPECTIK", "human", "for information", false))
	if out := c.agy(evStop); out != "" || len(c.f.ackedIDs()) != 1 || !c.f.sessions["s-1"].Idle {
		t.Fatalf("Stop went on for no question: %q", out)
	}
	c.f.add(chatMsg("chat-1", "KPECTIK", "human", "q-one", true))
	c.f.add(chatMsg("chat-1", "KPECTIK", "human", "q-two", true))
	if out := c.agy(evStop); !strings.Contains(out, `"decision":"continue"`) || !strings.Contains(out, "q-one") || !strings.Contains(out, "q-two") || strings.Contains(out, "for information") {
		t.Fatalf("Stop: %q", out)
	}
	for i := 2; i <= hookMaxStopBlocks+1; i++ {
		c.f.add(chatMsg("chat-1", "KPECTIK", "human", "more", true))
		if out := c.agy(evStop, `,"continuationActive":true`); (out != "") != (i <= hookMaxStopBlocks) {
			t.Fatalf("Stop %d in a row: %q", i, out)
		}
	}
}

// Output nobody got acknowledges nothing.
func TestAgyHookAcksAfterOutput(t *testing.T) {
	c := newAgyCase(t)
	c.agy(evSessionStart)
	c.f.add(chatMsg("chat-1", "KPECTIK", "human", "first", true))
	in := `{"conversationId":"s-1","hookEventName":"PreInvocation","cwd":` + strconv.Quote(c.folder) + `}`
	if err := agyHookRun(strings.NewReader(in), failWriter{}, c.env); err == nil || len(c.f.ackedIDs()) != 0 {
		t.Fatalf("%v, acked %v", err, c.f.ackedIDs())
	}
}

// Subagents, headless runs and agent-link's own turns are no sessions.
func TestAgyHookSkips(t *testing.T) {
	c := newAgyCase(t)
	c.agy(evSessionStart, `,"rootConversationId":"parent"`)
	for _, flag := range []string{"-p", "--print", "--prompt=hi", "-input-format=stream-json"} {
		newAgyArgs(t, flag)
		c.agy(evSessionStart)
	}
	newAgyArgs(t, "--model", "x")
	t.Setenv(envSeat, "seat-1")
	c.agy(evSessionStart)
	if len(c.f.sessions) != 0 {
		t.Fatalf("registered %+v", c.f.sessions)
	}
}

func newAgyArgs(t *testing.T, args ...string) {
	t.Helper()
	old := agyProcess
	agyProcess = func() (int, []string) { return 42, append([]string{"agy"}, args...) }
	t.Cleanup(func() { agyProcess = old })
}

// With the app down the hook is silent and tries it again only later.
func TestAgyHookAppDown(t *testing.T) {
	c := newAgyCase(t)
	srv := httptest.NewServer(http.NotFoundHandler())
	up := c.env.api
	c.env.api = strings.TrimPrefix(srv.URL, "http://")
	srv.Close()
	c.agy("PreInvocation")
	c.env.api = up
	c.agy("PreInvocation")
	if len(c.f.sessions) != 0 {
		t.Fatal("dialed again at once")
	}
	c.now = c.now.Add(agyDownWait)
	c.agy("PreInvocation")
	if len(c.f.sessions) != 1 {
		t.Fatal("not registered once the app is up")
	}
}

// The model comes from the event, else (Claude Code) from the transcript's
// last main-agent answer; what cannot be told keeps the known one.
func TestHookReportsModel(t *testing.T) {
	c := newHookCase(t)
	path := filepath.Join(t.TempDir(), "t.jsonl")
	line := func(model string, side bool) string {
		return `{"type":"assistant","isSidechain":` + strconv.FormatBool(side) + `,"message":{"model":"` + model + `"}}` + "\n"
	}
	if err := os.WriteFile(path, []byte(line("claude-old", false)+line("claude-new", false)+line("claude-sub", true)+line("<synthetic>", false)+"{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	model := func(client, want, event string, extra ...string) {
		t.Helper()
		c.run(client, event, extra...)
		if got := c.f.sessions["s-1"].Model; got != want {
			t.Fatalf("%s: model %q, want %q", client, got, want)
		}
	}
	model(hookClaude, "", evSessionStart)
	model(hookClaude, "claude-new", evPrompt, `,"transcript_path":`+strconv.Quote(path))
	model(hookClaude, "claude-new", evPrompt)
	model(hookCodex, "gpt-x", evPrompt, `,"model":"gpt-x"`)
	model(hookCodex, "gpt-x", evPrompt, `,"model":{"id":"odd"}`)
}

func TestHookInstallAgy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	var out, errOut bytes.Buffer
	for range 2 {
		if code := runHookInstall([]string{hookAgy}, &out, &errOut); code != 0 {
			t.Fatalf("exit %d: %s", code, errOut.String())
		}
	}
	data, err := os.ReadFile(filepath.Clean(filepath.Join(home, ".gemini", "config", "hooks.json")))
	if err != nil || strings.Count(string(data), "hook agy") != 3 {
		t.Fatalf("%v\n%s", err, data)
	}
	if code := runHookInstall(nil, &out, &errOut); code != 1 {
		t.Fatalf("no client: exit %d", code)
	}
}
