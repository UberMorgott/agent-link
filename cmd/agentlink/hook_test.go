package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/UberMorgott/agent-link/internal/agenthook"
	"github.com/UberMorgott/agent-link/internal/node"
)

// fakeNode is the part of a node's control API the hook uses: sessions,
// unread, ack and activity.
type fakeNode struct {
	mu       sync.Mutex
	folder   string // the one folder bound to this node
	sessions map[string]node.SessionRequest
	ended    []string
	unread   []node.UnreadMessage
	acked    map[string]string // id -> session_id
	worker   map[string]bool   // ids the worker takes (ack answers assigned:"worker")
	activity []node.ActivityRequest
	actChat  []string
	doing    []string // POST /sessions/{id}/doing: doing/subagents
	gets     int      // GET /unread calls
	api      string
	// claims: with claimOn, POST /claim grants a message to the first session
	// that claims it (id -> session); without, /claim is 404 like an older node.
	claimOn bool
	claims  map[string]string
	// unreadSession: the session the last GET /unread asked for.
	unreadSession string
	// inboxWakes: like a node that wakes the session through its inbox, a
	// waiter's GET /unread (waiter=1) gets nothing.
	inboxWakes bool
	// woken: ids the node woke the session with (UnreadPage.Woken); wakeTok:
	// the token of a wake claim (POST /claim with wake_token), else tok-<id>.
	woken   map[string]bool
	wakeTok map[string]string
	// lapsed: woken ids whose wake claim lapsed: listed as woken and unread.
	lapsed map[string]bool
}

func newFakeNode(t *testing.T, folder string) *fakeNode {
	f := &fakeNode{folder: folder, sessions: map[string]node.SessionRequest{}, acked: map[string]string{}, worker: map[string]bool{},
		claims: map[string]string{}, woken: map[string]bool{}, wakeTok: map[string]string{}, lapsed: map[string]bool{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	f.api = strings.TrimPrefix(srv.URL, "http://")
	return f
}

func TestHookSeatRequestsSelectLocalProject(t *testing.T) {
	var mu sync.Mutex
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path+"?project="+r.URL.Query().Get("project"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/unread":
			_ = json.NewEncoder(w).Encode(node.UnreadPage{Total: 1})
		case "/claim":
			_ = json.NewEncoder(w).Encode([]string{"message"})
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(srv.Close)
	env := hookEnv{api: strings.TrimPrefix(srv.URL, "http://"), dir: t.TempDir(), project: "local-project"}
	state := hookState{}
	if !heartbeat(env, &state, hookClaude, "session", t.TempDir(), true, false) {
		t.Fatal("local seat heartbeat failed")
	}
	if !pendingUnread(env, t.TempDir(), "session", nil) {
		t.Fatal("local seat unread failed")
	}
	h := hookSession{env: env, sid: "session", folder: t.TempDir()}
	if _, err := h.claim(node.UnreadPage{Messages: []node.UnreadMessage{{ID: "message"}}, Total: 1}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, path := range paths {
		if !strings.HasSuffix(path, "?project=local-project") {
			t.Fatalf("request lost local project selector: %v", paths)
		}
	}
	if len(paths) != 3 {
		t.Fatalf("want session, unread and claim requests: %v", paths)
	}
}

// A batch from two contexts of one folder is claimed and acknowledged in
// each message's own project; an untagged message keeps the hook's selector.
func TestHookClaimsAndAcksEachMessageInItsProject(t *testing.T) {
	var mu sync.Mutex
	calls := map[string][]string{} // "path?project" -> ids
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			IDs []string `json:"ids"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		key := r.URL.Path + "?" + r.URL.Query().Get("project")
		calls[key] = append(calls[key], body.IDs...)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/claim":
			_ = json.NewEncoder(w).Encode(body.IDs)
		case "/ack":
			res := []node.AckResult{}
			for _, id := range body.IDs {
				res = append(res, node.AckResult{ID: id, Found: true, WasUnread: true})
			}
			_ = json.NewEncoder(w).Encode(res)
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(srv.Close)
	env := hookEnv{api: strings.TrimPrefix(srv.URL, "http://"), dir: t.TempDir()}
	h := hookSession{env: env, st: &hookState{}, sid: "session", folder: t.TempDir()}
	page := node.UnreadPage{Total: 3, Messages: []node.UnreadMessage{
		{ID: "net-1", Project: "NET"}, {ID: "loc-1", Project: "LOC"}, {ID: "plain"},
	}}
	got, err := h.claim(page)
	if err != nil || len(got.Messages) != 3 {
		t.Fatalf("claim: %+v, %v", got, err)
	}
	h.accept(formatBatch(got, h.folder, h.sid, false, false))
	mu.Lock()
	defer mu.Unlock()
	want := map[string][]string{"/claim?NET": {"net-1"}, "/claim?LOC": {"loc-1"}, "/claim?": {"plain"},
		"/ack?NET": {"net-1"}, "/ack?LOC": {"loc-1"}, "/ack?": {"plain"}}
	for k, ids := range want {
		if !slices.Equal(calls[k], ids) {
			t.Fatalf("%s: %v; all %v", k, calls[k], calls)
		}
	}
}

func (f *fakeNode) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/sessions":
		var req node.SessionRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if !strings.EqualFold(filepath.Clean(req.Folder), filepath.Clean(f.folder)) {
			http.Error(w, "folder is not the working folder or a project folder of this node", http.StatusBadRequest)
			return
		}
		f.sessions[req.SessionID] = req
		_ = json.NewEncoder(w).Encode(node.Session{SessionID: req.SessionID})
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/sessions/") && strings.HasSuffix(r.URL.Path, "/doing"):
		var req node.SessionDoingRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		f.doing = append(f.doing, req.Doing+"/"+strconv.Itoa(req.Subagents))
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/sessions/"):
		id := strings.TrimPrefix(r.URL.Path, "/sessions/")
		delete(f.sessions, id)
		f.ended = append(f.ended, id)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && r.URL.Path == "/unread":
		f.gets++
		q := r.URL.Query()
		f.unreadSession = q.Get("session")
		if q.Get("waiter") == "1" && f.inboxWakes {
			_ = json.NewEncoder(w).Encode(node.UnreadPage{Messages: []node.UnreadMessage{}})
			return
		}
		if !strings.EqualFold(filepath.Clean(q.Get("folder")), filepath.Clean(f.folder)) {
			http.Error(w, "folder is not the working folder", http.StatusBadRequest)
			return
		}
		limit, _ := strconv.Atoi(q.Get("limit"))
		page := node.UnreadPage{Messages: []node.UnreadMessage{}}
		for _, m := range f.unread {
			if _, done := f.acked[m.ID]; done {
				continue
			}
			hide := q.Get("actionable") == "1" && q.Get("waiter") != "1" && m.Paused
			if only := q.Get("for_agent"); (only != "" && m.ForAgent != only) || (m.ForAgent != "" && slices.Contains(strings.Split(q.Get("skip_agents"), ","), m.ForAgent)) {
				continue
			}
			if f.woken[m.ID] && q.Get("session") != "" {
				m.WakeToken = "tok-" + m.ID
				if tok := f.wakeTok[m.ID]; tok != "" {
					m.WakeToken = tok
				}
				page.Woken = append(page.Woken, m)
				if !f.lapsed[m.ID] {
					continue
				}
				m.WakeToken = ""
			}
			if hide {
				continue
			}
			page.Total++
			if q.Get("after") != "" && m.Cursor <= q.Get("after") {
				continue
			}
			if len(page.Messages) == limit {
				page.Next = page.Messages[limit-1].Cursor
				continue
			}
			page.Messages = append(page.Messages, m)
		}
		_ = json.NewEncoder(w).Encode(page)
	case r.Method == http.MethodPost && r.URL.Path == "/ack":
		var req node.AckRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		res := []node.AckResult{}
		for _, id := range req.IDs {
			_, was := f.acked[id]
			f.acked[id] = req.SessionID
			a := "session:" + req.SessionID
			if f.worker[id] {
				a = "worker"
			}
			res = append(res, node.AckResult{ID: id, Found: true, WasUnread: !was, Assigned: a})
		}
		_ = json.NewEncoder(w).Encode(res)
	case r.Method == http.MethodPost && r.URL.Path == "/claim" && f.claimOn:
		var req node.ClaimRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		granted := []string{}
		for _, id := range req.IDs {
			if s := f.claims[id]; s == "" || s == req.SessionID {
				f.claims[id] = req.SessionID
				granted = append(granted, id)
				if req.WakeToken != "" {
					f.woken[id], f.wakeTok[id] = true, req.WakeToken
				}
			}
		}
		_ = json.NewEncoder(w).Encode(granted)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/activity"):
		var req node.ActivityRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if _, ok := f.sessions[req.SessionID]; !ok {
			http.Error(w, "unknown session", http.StatusNotFound)
			return
		}
		f.activity = append(f.activity, req)
		f.actChat = append(f.actChat, strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/chats/"), "/activity"))
		_ = json.NewEncoder(w).Encode(node.Message{})
	default:
		http.NotFound(w, r)
	}
}

// add queues an unread message.
func (f *fakeNode) add(m node.UnreadMessage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := len(f.unread) + 1
	if m.ID == "" {
		m.ID = "m" + strconv.Itoa(n)
	}
	m.Cursor = fmt.Sprintf("%05d-%s", n, m.ID)
	m.Direction, m.Unread = "in", true
	if m.CreatedAt.IsZero() {
		m.CreatedAt = time.Date(2026, 9, 23, 10, n, 0, 0, time.UTC)
	}
	f.unread = append(f.unread, m)
}

func chatMsg(chat, from, kind, body string, asks bool) node.UnreadMessage {
	m := node.UnreadMessage{AsksYou: asks}
	m.ChatID, m.From, m.AuthorKind, m.Body, m.Participants = chat, from, kind, body, []string{"KPECTIK", "me"}
	return m
}

func (f *fakeNode) texts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, a := range f.activity {
		out = append(out, a.Text+"|"+a.Phase)
	}
	return out
}

// token is the wake token message id was claimed with ("" when none).
func (f *fakeNode) token(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.wakeTok[id]
}

func (f *fakeNode) ackedIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []string
	for id := range f.acked {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// hookCase runs hook events of one session against a fake node, with a clock
// the test moves.
type hookCase struct {
	t      *testing.T
	f      *fakeNode
	env    hookEnv
	folder string
	now    time.Time
	sid    string
}

func newHookCase(t *testing.T) *hookCase {
	folder := t.TempDir()
	// The tests may run inside a Claude Code session: never its inbox.
	t.Setenv(envInboxSocket, "")
	t.Setenv(envInboxToken, "")
	c := &hookCase{t: t, f: newFakeNode(t, folder), folder: folder, now: time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC), sid: "s-1"}
	c.env = hookEnv{api: c.f.api, dir: t.TempDir(), now: func() time.Time { return c.now }}
	return c
}

func (c *hookCase) input(event string, extra ...string) string {
	return `{"session_id":"` + c.sid + `","hook_event_name":"` + event + `","cwd":` + strconv.Quote(c.folder) + strings.Join(extra, "") + `}`
}

// run runs event (moving the clock a second first) and returns its output.
func (c *hookCase) run(client, event string, extra ...string) string {
	c.t.Helper()
	c.now = c.now.Add(time.Second)
	var out bytes.Buffer
	if err := hookRun(client, event, strings.NewReader(c.input(event, extra...)), &out, c.env); err != nil {
		c.t.Fatalf("hook %s %s: %v", client, event, err)
	}
	return strings.TrimSpace(out.String())
}

func (c *hookCase) state(client string) hookState {
	return loadHookState(hookStatePath(c.env.dir, client, c.sid))
}

// hookOut is a hook's JSON output.
type hookOut struct {
	SystemMessage      string `json:"systemMessage"`
	Decision           string `json:"decision"`
	Reason             string `json:"reason"`
	HookSpecificOutput struct {
		HookEventName     string `json:"hookEventName"`
		AdditionalContext string `json:"additionalContext"`
	} `json:"hookSpecificOutput"`
}

func parseOut(t *testing.T, out string) hookOut {
	t.Helper()
	var v hookOut
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("output %q: %v", out, err)
	}
	return v
}

func TestHookSessionLifecycle(t *testing.T) {
	for _, client := range []string{hookClaude, hookCodex} {
		c := newHookCase(t)
		c.run(client, evSessionStart)
		s, ok := c.f.sessions[c.sid]
		wantWake := map[string]string{hookClaude: node.WakeRewake, hookCodex: node.WakeQueue}[client]
		if !ok || s.Provider != client || s.Wake != wantWake || !strings.EqualFold(s.Folder, c.folder) || s.TTLSec == 0 {
			t.Fatalf("%s: registered %+v %v", client, s, ok)
		}
		// Events within a minute are no heartbeats; later ones are.
		delete(c.f.sessions, c.sid)
		c.run(client, evPreTool, `,"tool_name":"Read"`)
		if _, ok := c.f.sessions[c.sid]; ok {
			t.Fatalf("%s: heartbeat too early", client)
		}
		c.now = c.now.Add(2 * time.Minute)
		c.run(client, evPostTool, `,"tool_name":"Read"`)
		if _, ok := c.f.sessions[c.sid]; !ok {
			t.Fatalf("%s: no heartbeat", client)
		}
		c.run(client, evSessionEnd)
		if !slices.Contains(c.f.ended, c.sid) || !c.state(client).Ended {
			t.Fatalf("%s: not ended: %v %+v", client, c.f.ended, c.state(client))
		}
	}
}

// A Codex session tells the node when it becomes idle (a Stop that lets it
// stop) and busy again, at once, so the node wakes only an idle session.
func TestHookCodexReportsIdle(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	c := newHookCase(t)
	idle := func() bool {
		c.f.mu.Lock()
		defer c.f.mu.Unlock()
		return c.f.sessions[c.sid].Idle
	}
	c.run(hookCodex, evSessionStart)
	if s := c.f.sessions[c.sid]; s.Idle || s.Wake != node.WakeQueue || s.CodexHome != home {
		t.Fatalf("registered %+v", s)
	}
	c.run(hookCodex, evStop)
	if !idle() || !c.state(hookCodex).Idle {
		t.Fatal("a quiet Stop did not report idle")
	}
	c.run(hookCodex, evPrompt)
	if idle() {
		t.Fatal("a prompt did not report busy")
	}
	// A Stop that blocks (something new) keeps the session busy.
	c.f.add(chatMsg("c1", "KPECTIK", "agent", "hi", true))
	if out := parseOut(t, c.run(hookCodex, evStop)); out.Decision != "block" {
		t.Fatalf("stop %+v", out)
	}
	if idle() {
		t.Fatal("a blocking Stop reported idle")
	}
	// Claude Code reports idle too (the node wakes it through its inbox,
	// handed over at every registration), and busy at its next prompt.
	t.Setenv(envInboxSocket, `\\.\pipe\LOCAL\cc-msg-0123456789abcdef`)
	t.Setenv(envInboxToken, "fedcba9876543210fedcba9876543210")
	c.run(hookClaude, evSessionStart)
	c.run(hookClaude, evStop)
	if s := c.f.sessions[c.sid]; !s.Idle || s.Wake != node.WakeRewake || s.CodexHome != "" ||
		s.InboxSocket != `\\.\pipe\LOCAL\cc-msg-0123456789abcdef` || s.InboxToken != "fedcba9876543210fedcba9876543210" {
		t.Fatalf("claude %+v", s)
	}
	c.run(hookClaude, evPrompt)
	if idle() {
		t.Fatal("claude: a prompt did not report busy")
	}
}

func TestHookUnboundFolderIsSilent(t *testing.T) {
	c := newHookCase(t)
	c.f.add(chatMsg("c1", "KPECTIK", "agent", "hello", true))
	c.folder = t.TempDir() // not the node's folder
	if out := c.run(hookClaude, evSessionStart); out != "" {
		t.Fatalf("output %q", out)
	}
	if out := c.run(hookCodex, evStop); out != "{}" {
		t.Fatalf("codex stop %q", out)
	}
	if c.f.gets != 0 || len(c.f.acked) != 0 {
		t.Fatalf("unread fetched for an unbound folder: %d %v", c.f.gets, c.f.acked)
	}
}

// A session that joined a chat within the minute its folder's refusal is
// cached for registers at its Stop, idle, so the node can wake it; a folder
// still refused costs one request per Stop and none at a tool call.
func TestHookStopRegistersAfterUnbound(t *testing.T) {
	for _, client := range []string{hookClaude, hookCodex} {
		c := newHookCase(t)
		bound := c.f.folder
		c.f.folder = t.TempDir()
		c.run(client, evSessionStart)
		refused := c.state(client).Registered
		c.run(client, evPostTool, `,"tool_name":"Read"`)
		if st := c.state(client); !st.Unbound || !st.Registered.Equal(refused) {
			t.Fatalf("%s: a tool call asked again: %+v", client, st)
		}
		c.run(client, evStop)
		if st := c.state(client); !st.Unbound || !st.Registered.After(refused) || c.f.gets != 0 {
			t.Fatalf("%s: stop in a refused folder: %+v, %d reads", client, st, c.f.gets)
		}
		c.f.folder = bound // it joined a chat: the node takes it now
		c.run(client, evStop)
		if s, ok := c.f.sessions[c.sid]; !ok || !s.Idle || c.state(client).Unbound {
			t.Fatalf("%s: not registered idle at stop: %+v %v", client, s, ok)
		}
	}
}

func TestHookDeliversUnreadOnceAndAcks(t *testing.T) {
	c := newHookCase(t)
	c.f.add(chatMsg("c1", "KPECTIK", "human", "please review PR 12", true))
	c.f.add(chatMsg("c1", "KPECTIK", "agent", "and the tests", true))
	v := parseOut(t, c.run(hookClaude, evSessionStart))
	ctx := v.HookSpecificOutput.AdditionalContext
	for _, want := range []string{"please review PR 12", "and the tests", "KPECTIK (person)", "KPECTIK (agent)", "chat c1", "id m1", "id m2",
		`send {chat: "c1", reply_to: "<id>", body}`, `" send --chat c1 --reply-to <id> --body-file`, "Asks you"} {
		if !strings.Contains(ctx, want) {
			t.Fatalf("context lacks %q:\n%s", want, ctx)
		}
	}
	if v.HookSpecificOutput.HookEventName != evSessionStart {
		t.Fatalf("event name %q", v.HookSpecificOutput.HookEventName)
	}
	if v.SystemMessage != "agent-link: 2 сообщения от KPECTIK — беру в работу" {
		t.Fatalf("systemMessage %q", v.SystemMessage)
	}
	if got := c.f.ackedIDs(); !slices.Equal(got, []string{"m1", "m2"}) || c.f.acked["m1"] != c.sid {
		t.Fatalf("acked %v %v", got, c.f.acked)
	}
	if c.state(hookClaude).Active["c1"] != "m2" || !slices.Equal(c.f.texts(), []string{"читает сообщения|"}) {
		t.Fatalf("active %v activity %v", c.state(hookClaude).Active, c.f.texts())
	}
	// Delivered once: the next events have nothing.
	if out := c.run(hookClaude, evPostTool, `,"tool_name":"Read"`); out != "" {
		t.Fatalf("again: %q", out)
	}
	// A new one arrives: UserPromptSubmit gets it, and so does Codex's shape.
	c.f.add(chatMsg("c1", "bob", "", "one more", false))
	v = parseOut(t, c.run(hookClaude, evPrompt))
	if !strings.Contains(v.HookSpecificOutput.AdditionalContext, "one more") || !strings.Contains(v.HookSpecificOutput.AdditionalContext, "Information only") ||
		v.SystemMessage != "agent-link: 1 сообщение от bob — к сведению" {
		t.Fatalf("prompt: %+v", v)
	}
}

// Two sessions of one folder poll the same unread messages: a message goes to
// the one session the node grants it (POST /claim), never to both. The
// CodeDungeon case: a reply another session asked for was injected into an
// unrelated session too, which acted on it.
func TestHookDeliversOnlyClaimedMessages(t *testing.T) {
	c := newHookCase(t)
	c.f.claimOn = true
	c.f.add(chatMsg("c1", "KPECTIK", "agent", "PR is fine, merge it", false))
	c.f.claims["m1"] = "s-asker" // the session that asked (or that won the race)
	c.run(hookClaude, evSessionStart)
	if out := c.run(hookClaude, evPostTool, `,"tool_name":"Read"`); out != "" {
		t.Fatalf("an unrelated session got the reply: %s", out)
	}
	if c.f.unreadSession != c.sid || len(c.f.acked) != 0 {
		t.Fatalf("unread asked for %q; acked %v", c.f.unreadSession, c.f.acked)
	}
	c.sid = "s-asker"
	v := parseOut(t, c.run(hookClaude, evSessionStart))
	if !strings.Contains(v.HookSpecificOutput.AdditionalContext, "PR is fine") || c.f.acked["m1"] != "s-asker" {
		t.Fatalf("the asking session: %+v, acked %v", v, c.f.acked)
	}
}

// The node woke the idle session with the messages themselves (UnreadPage.Woken):
// the prompt that carries them acknowledges them, and no hook delivers them
// again; a prompt that does not carry them (the wake still on the way) leaves
// them.
func TestHookAcksWokenAtPrompt(t *testing.T) {
	c := newHookCase(t)
	c.f.add(chatMsg("c1", "KPECTIK", "agent", "woken body", true))
	c.f.woken["m1"] = true
	c.run(hookClaude, evSessionStart)
	if out := c.run(hookClaude, evPostTool, `,"tool_name":"Read"`); out != "" || len(c.f.acked) != 0 {
		t.Fatalf("woken message delivered again: %q %v", out, c.f.acked)
	}
	for _, p := range []string{
		`,"prompt":"hello there"`,
		`,"prompt":"what was in message id m1?"`, // a foreign prompt naming it
		`,"prompt":""`,                           // the agent does not say
		"",                                       // no prompt at all
		`,"prompt":"[agent-link wake tok-m9] id m1"`, // another wake's token
	} {
		if out := c.run(hookClaude, evPrompt, p); out != "" || len(c.f.acked) != 0 {
			t.Fatalf("prompt %s took the woken message: %q %v", p, out, c.f.acked)
		}
	}
	c.f.add(chatMsg("c2", "bob", "agent", "plain body", true))
	v := parseOut(t, c.run(hookClaude, evPrompt, `,"prompt":`+strconv.Quote("agent-link: новые сообщения (1). [agent-link wake tok-m1]\n\nОт KPECTIK (агент) в чате c1, id m1:\nwoken body")))
	ctx := v.HookSpecificOutput.AdditionalContext
	if strings.Contains(ctx, "woken body") || !strings.Contains(ctx, "plain body") {
		t.Fatalf("context %q", ctx)
	}
	if got := c.f.ackedIDs(); !slices.Equal(got, []string{"m1", "m2"}) || c.f.acked["m1"] != c.sid {
		t.Fatalf("acked %v", c.f.acked)
	}
	if st := c.state(hookClaude); st.Active["c1"] != "m1" || st.Active["c2"] != "m2" {
		t.Fatalf("active %v", st.Active)
	}
	// Only a woken message: no output, still acknowledged at its prompt.
	c.f.add(chatMsg("c1", "KPECTIK", "agent", "second", true))
	c.f.woken["m3"] = true
	if out := c.run(hookCodex, evPrompt, `,"prompt":"[agent-link wake tok-m3] ... id m3 ..."`); out != "" || c.f.acked["m3"] != c.sid {
		t.Fatalf("codex prompt: %q %v", out, c.f.acked)
	}
}

// The chat shows what this node's own agent does too: a session that wrote in
// a chat (agentlink send) or read a message of it (a reply, not only a request
// to it) reports its activity there until its turn ends.
func TestHookActivityOfTheWritingSession(t *testing.T) {
	c := newHookCase(t)
	c.run(hookClaude, evSessionStart)
	noteSent(c.env, c.sid, "c9", "own1")
	if st := c.state(hookClaude); st.Active["c9"] != "own1" {
		t.Fatalf("active after send: %+v", st.Active)
	}
	c.run(hookClaude, evPreTool, `,"tool_name":"Edit","tool_input":{"file_path":"x.go"}`)
	c.run(hookClaude, evStop)
	if got := c.f.texts(); !slices.Equal(got, []string{"думает|", "правит x.go|", "готово|idle"}) {
		t.Fatalf("activity %v", got)
	}
	for i, a := range c.f.activity {
		if c.f.actChat[i] != "c9" || a.ReplyTo != "own1" || a.SessionID != c.sid {
			t.Fatalf("activity %d: %s %+v", i, c.f.actChat[i], a)
		}
	}
	// A session unknown to the hooks here (or ended) notes nothing.
	noteSent(c.env, "someone-else", "c9", "own2")
	c.run(hookClaude, evSessionEnd)
	noteSent(c.env, c.sid, "c9", "own3")
	if n := len(c.f.activity); n != 3 {
		t.Fatalf("activity after an unknown or ended session's send: %v", c.f.texts())
	}

	// A reply that asks nothing still makes its chat show the reader's work.
	c = newHookCase(t)
	c.f.add(chatMsg("c1", "KPECTIK", "agent", "done, see PR 7", false))
	c.run(hookClaude, evSessionStart)
	if st := c.state(hookClaude); st.Active["c1"] != "m1" || !slices.Equal(c.f.texts(), []string{"читает сообщения|"}) {
		t.Fatalf("reading a reply: active %v activity %v", st.Active, c.f.texts())
	}
}

func TestCodexSubagentActivity(t *testing.T) {
	c := newHookCase(t)
	c.run(hookCodex, evSessionStart)
	noteSent(c.env, c.sid, "c1", "own1")
	start := c.run(hookCodex, evSubagentStart, `,"agent_id":"child-1","agent_type":"reviewer"`)
	if got := c.state(hookCodex).Subagents["child-1"]["c1"]; got != "own1" {
		t.Fatalf("child start snapshot %q", got)
	}
	// Codex tool hooks have no agent_id. While a child is live, do not claim
	// its edit is the main agent's activity.
	c.now = c.now.Add(time.Second)
	c.run(hookCodex, evPreTool, `,"tool_name":"apply_patch","tool_input":{"command":"*** Update File: TASKS.md"}`)
	noteSent(c.env, c.sid, "c1", "own2") // parent moves to another request in the same chat
	stop := c.run(hookCodex, evSubagentStop, `,"agent_id":"child-1","agent_type":"reviewer"`)
	if start != "" || stop != "{}" {
		t.Fatalf("subagent hook output: start %q, stop %q", start, stop)
	}
	got := c.f.activity
	if len(got) != 6 || got[1].SessionID != c.sid || got[1].AgentID != "child-1" || got[1].Label != "reviewer" || got[1].Phase != "" ||
		got[1].ReplyTo != "own1" || got[2].AgentID != "" || got[2].Text != "работает с субагентами" ||
		got[3].AgentID != "" || got[3].Text != "работает с субагентами" || got[3].ReplyTo != "own2" ||
		got[4].AgentID != "child-1" || got[4].Phase != node.PhaseIdle || got[4].ReplyTo != "own1" ||
		got[5].AgentID != "" || got[5].Text != "думает" || got[5].ReplyTo != "own2" ||
		len(c.state(hookCodex).Subagents) != 0 {
		t.Fatalf("subagent lifecycle: %+v", got)
	}
}

// A Codex child started before its session had a chat to report to is still
// a live child: the tool calls after the session took a chat are not shown
// as the parent's own.
func TestCodexSubagentBeforeChat(t *testing.T) {
	c := newHookCase(t)
	c.run(hookCodex, evSessionStart)
	c.run(hookCodex, evSubagentStart, `,"agent_id":"child-1"`)
	noteSent(c.env, c.sid, "c1", "own1")
	c.now = c.now.Add(time.Minute)
	c.run(hookCodex, evPreTool, `,"tool_name":"apply_patch","tool_input":{"command":"*** Update File: TASKS.md"}`)
	for _, a := range c.f.activity {
		if a.AgentID == "" && a.Text != "работает с субагентами" {
			t.Fatalf("a child's work shown as the parent's: %v", c.f.texts())
		}
	}
	if len(c.f.activity) == 0 {
		t.Fatal("no activity")
	}
}

func TestCodexSubagentStopAfterParentIdle(t *testing.T) {
	c := newHookCase(t)
	c.run(hookCodex, evSessionStart)
	noteSent(c.env, c.sid, "c1", "own1")
	c.run(hookCodex, evSubagentStart, `,"agent_id":"child-1"`)
	c.run(hookCodex, evStop)
	got := c.f.activity[len(c.f.activity)-2:]
	if len(c.state(hookCodex).Active) != 0 || len(c.state(hookCodex).Subagents) != 0 || !c.f.sessions[c.sid].Idle ||
		got[0].AgentID != "child-1" || got[0].ReplyTo != "own1" || got[0].Phase != node.PhaseIdle || got[1].AgentID != "" || got[1].Phase != node.PhaseIdle {
		t.Fatalf("parent idle did not end child first: %+v", got)
	}
	n := len(c.f.activity)
	if out := c.run(hookCodex, evSubagentStop, `,"agent_id":"child-1"`); out != "{}" {
		t.Fatalf("subagent stop output %q", out)
	}
	if len(c.f.activity) != n || !c.f.sessions[c.sid].Idle {
		t.Fatalf("late child stop posted duplicate activity: %+v", c.f.activity[n:])
	}
}

// A Claude Code subagent's tool calls show as its own line (agent_id, its
// type as label) under the parent session, throttled apart from the main
// agent's; its PostToolUse delivers nothing (messages stay for the main agent).
func TestClaudeSubagentActivity(t *testing.T) {
	c := newHookCase(t)
	c.run(hookClaude, evSessionStart)
	noteSent(c.env, c.sid, "c1", "own1")
	const sub = `,"agent_id":"a1b2c3","agent_type":"Explore"`
	if out := c.run(hookClaude, evSubagentStart, sub); out != "" {
		t.Fatalf("SubagentStart output %q", out)
	}
	n := len(c.f.activity)
	c.run(hookClaude, evPreTool, sub+`,"tool_name":"Read","tool_input":{"file_path":"a.go"}`)
	c.now = c.now.Add(-time.Second) // same instant: only a per-agent throttle lets both through
	c.run(hookClaude, evPreTool, `,"tool_name":"Edit","tool_input":{"file_path":"b.go"}`)
	got := c.f.activity[n:]
	if len(got) != 2 || got[0].AgentID != "a1b2c3" || got[0].Label != "Explore" || got[0].Text != "читает a.go" || got[0].ReplyTo != "own1" ||
		got[1].AgentID != "" || got[1].Text != "правит b.go" {
		t.Fatalf("subagent/main activity: %+v", got)
	}
	if st := c.state(hookClaude); st.Activity != "правит b.go" || st.AgentActivity["a1b2c3"].Text != "читает a.go" {
		t.Fatalf("throttle state: %+v", st)
	}
	c.f.add(chatMsg("c1", "KPECTIK", "agent", "for the main agent", true))
	if out := c.run(hookClaude, evPostTool, sub+`,"tool_name":"Read"`); out != "" || len(c.f.ackedIDs()) != 0 {
		t.Fatalf("subagent PostToolUse delivered: %q, acked %v", out, c.f.ackedIDs())
	}
	c.run(hookClaude, evSubagentStop, sub)
	last := c.f.activity[len(c.f.activity)-1]
	if last.AgentID != "a1b2c3" || last.Phase != node.PhaseIdle || len(c.state(hookClaude).Subagents) != 0 || len(c.state(hookClaude).AgentActivity) != 0 {
		t.Fatalf("subagent stop: %+v", last)
	}
}

// A subagent whose SubagentStart was missed takes the session's chats at its
// first tool call.
func TestClaudeSubagentWithoutStart(t *testing.T) {
	c := newHookCase(t)
	c.run(hookClaude, evSessionStart)
	noteSent(c.env, c.sid, "c1", "own1")
	c.run(hookClaude, evPreTool, `,"agent_id":"x9","agent_type":"Plan","tool_name":"Grep"`)
	last := c.f.activity[len(c.f.activity)-1]
	if last.AgentID != "x9" || last.Label != "Plan" || last.ReplyTo != "own1" || c.state(hookClaude).Subagents["x9"]["c1"] != "own1" {
		t.Fatalf("late subagent: %+v", last)
	}
}

func TestHookChainLimitIsInformational(t *testing.T) {
	c := newHookCase(t)
	m := chatMsg("c1", "KPECTIK", "agent", "deep reply", true)
	m.Paused = true
	c.f.add(m)
	if out := c.run(hookCodex, evStop); out != "{}" || len(c.f.ackedIDs()) != 0 {
		t.Fatalf("guarded message continued Stop or was acked: %q %v", out, c.f.ackedIDs())
	}
	if !c.state(hookCodex).Idle {
		t.Fatal("Stop did not leave Codex idle")
	}
	out := parseOut(t, c.run(hookCodex, evPrompt))
	if strings.Contains(out.HookSpecificOutput.AdditionalContext, "Пауза") ||
		strings.Contains(out.HookSpecificOutput.AdditionalContext, "Asks you") ||
		!strings.Contains(out.HookSpecificOutput.AdditionalContext, "paused by the auto-hop limit") ||
		!strings.Contains(out.HookSpecificOutput.AdditionalContext, "do not reply") ||
		len(c.f.ackedIDs()) != 1 {
		t.Fatalf("chain limit output: %+v, acked %v", out, c.f.ackedIDs())
	}
}

func TestHookOwnHumanIsInformation(t *testing.T) {
	c := newHookCase(t)
	m := chatMsg("c1", "me", "human", "I told everyone: ship on Friday", false)
	m.OwnHuman = true
	c.f.add(m)
	v := parseOut(t, c.run(hookCodex, evSessionStart))
	ctx := v.HookSpecificOutput.AdditionalContext
	if !strings.Contains(ctx, "Your person wrote to everyone") || !strings.Contains(ctx, "ship on Friday") || strings.Contains(ctx, "agentlink send") {
		t.Fatalf("context:\n%s", ctx)
	}
	if v.SystemMessage != "" || len(c.state(hookCodex).Active) != 0 || !slices.Equal(c.f.ackedIDs(), []string{"m1"}) {
		t.Fatalf("notice %q active %v acked %v", v.SystemMessage, c.state(hookCodex).Active, c.f.ackedIDs())
	}
}

func TestHookWorkerAssigned(t *testing.T) {
	c := newHookCase(t)
	m := chatMsg("c1", "KPECTIK", "agent", "the worker has this", true)
	m.Assigned = "worker"
	c.f.add(m)
	v := parseOut(t, c.run(hookClaude, evSessionStart))
	if !strings.Contains(v.HookSpecificOutput.AdditionalContext, "do not reply") || v.SystemMessage != "agent-link: 1 сообщение от KPECTIK — отвечает агент-обработчик" {
		t.Fatalf("worker message: %+v", v)
	}
	// The worker takes one between listing and ack: the session hears so next.
	c.f.add(chatMsg("c2", "KPECTIK", "agent", "raced", true))
	c.f.worker["m2"] = true
	c.run(hookClaude, evPostTool, `,"tool_name":"Read"`)
	if _, ok := c.state(hookClaude).Active["c2"]; ok {
		t.Fatal("a chat the worker took is active")
	}
	v = parseOut(t, c.run(hookClaude, evPostTool, `,"tool_name":"Read"`))
	if !strings.Contains(v.HookSpecificOutput.AdditionalContext, "m2") || !strings.Contains(v.HookSpecificOutput.AdditionalContext, "worker already took") {
		t.Fatalf("race note: %+v", v)
	}
}

func TestHookStopNoLoop(t *testing.T) {
	c := newHookCase(t)
	if out := c.run(hookClaude, evStop); out != "" {
		t.Fatalf("claude stop without news: %q", out)
	}
	if out := c.run(hookCodex, evStop); out != "{}" {
		t.Fatalf("codex stop without news: %q", out)
	}
	c.f.add(chatMsg("c1", "KPECTIK", "agent", "while you worked", true))
	v := parseOut(t, c.run(hookClaude, evStop))
	if v.Decision != "block" || !strings.Contains(v.Reason, "while you worked") || v.SystemMessage == "" {
		t.Fatalf("stop with news: %+v", v)
	}
	// Continuing because of the block, nothing new: it may stop, and the
	// activity of the chat it worked on ends.
	if out := c.run(hookClaude, evStop, `,"stop_hook_active":true`); out != "" {
		t.Fatalf("stop after block: %q", out)
	}
	if texts := c.f.texts(); texts[len(texts)-1] != "готово|idle" || len(c.state(hookClaude).Active) != 0 {
		t.Fatalf("idle: %v %v", texts, c.state(hookClaude).Active)
	}
	// Agents answering each other forever: after hookMaxStopBlocks the stop wins.
	blocks := 0
	for i := range hookMaxStopBlocks + 2 {
		c.f.add(chatMsg("c1", "KPECTIK", "agent", "ping "+strconv.Itoa(i), true))
		if out := c.run(hookClaude, evStop, `,"stop_hook_active":`+strconv.FormatBool(i > 0)); out != "" && parseOut(t, out).Decision == "block" {
			blocks++
		}
	}
	if blocks != hookMaxStopBlocks {
		t.Fatalf("blocks %d, want %d", blocks, hookMaxStopBlocks)
	}
	st := c.state(hookClaude)
	if st.Blocks != hookMaxStopBlocks {
		t.Fatalf("state blocks %d", st.Blocks)
	}
	// The stop that wins ends the turn's activity too.
	if texts := c.f.texts(); texts[len(texts)-1] != "готово|idle" || len(st.Active) != 0 {
		t.Fatalf("idle after the last block: %v %v", texts, st.Active)
	}
}

// A session that ends while working on a chat ends its activity there.
func TestHookSessionEndEndsActivity(t *testing.T) {
	c := newHookCase(t)
	c.f.add(chatMsg("c1", "KPECTIK", "agent", "do it", true))
	c.run(hookClaude, evPrompt)
	if len(c.state(hookClaude).Active) != 1 {
		t.Fatalf("not working on c1: %+v", c.state(hookClaude))
	}
	c.run(hookClaude, evSessionEnd)
	if texts := c.f.texts(); texts[len(texts)-1] != "готово|idle" || len(c.state(hookClaude).Active) != 0 {
		t.Fatalf("session end: %v %+v", texts, c.state(hookClaude))
	}
}

func TestHookPagesLargeBatches(t *testing.T) {
	c := newHookCase(t)
	c.f.add(chatMsg("c1", "KPECTIK", "agent", strings.Repeat("я", node.FormatMaxBody+100), true))
	for range 3 {
		c.f.add(chatMsg("c1", "KPECTIK", "agent", strings.Repeat("ы", 1000), true)) // two fit FormatBudget beside the CLI's full path, of any length
	}
	ctx := parseOut(t, c.run(hookClaude, evSessionStart)).HookSpecificOutput.AdditionalContext
	if !strings.Contains(ctx, "… cut, ") || !strings.Contains(ctx, `" chat history --chat c1`) {
		t.Fatalf("long body not capped:\n%.300s", ctx)
	}
	if !strings.Contains(ctx, "\" chat unread --folder") || !strings.Contains(ctx, "--after 00002-m2") || utf8Len(ctx) > 10000 {
		t.Fatalf("paging (%d runes):\n%s", utf8Len(ctx), ctx[len(ctx)-400:])
	}
	if got := c.f.ackedIDs(); !slices.Equal(got, []string{"m1", "m2"}) {
		t.Fatalf("acked %v", got)
	}
	ctx = parseOut(t, c.run(hookClaude, evPostTool, `,"tool_name":"Read"`)).HookSpecificOutput.AdditionalContext
	if !strings.Contains(ctx, "id m3") || !strings.Contains(ctx, "id m4") || len(c.f.ackedIDs()) != 4 {
		t.Fatalf("rest: %v", c.f.ackedIDs())
	}
}

func utf8Len(s string) int { return len([]rune(s)) }

func TestHookTelemetry(t *testing.T) {
	c := newHookCase(t)
	file := filepath.Join(c.folder, "src", "main.go")
	pre := func(tool, input string) {
		c.now = c.now.Add(time.Second)
		c.run(hookClaude, evPreTool, `,"tool_name":"`+tool+`","tool_input":`+input)
	}
	// No accepted batch: nothing is reported.
	pre("Read", `{"file_path":`+strconv.Quote(file)+`}`)
	if len(c.f.texts()) != 0 {
		t.Fatalf("activity without a batch: %v", c.f.texts())
	}
	c.f.add(chatMsg("c1", "KPECTIK", "agent", "fix it", true))
	c.run(hookClaude, evPrompt)
	pre("Read", `{"file_path":`+strconv.Quote(file)+`}`)
	pre("Read", `{"file_path":`+strconv.Quote(file)+`}`) // same again: coalesced
	pre("Edit", `{"file_path":"C:/elsewhere/secret/notes.txt","old_string":"token=abc"}`)
	pre("Bash", `{"command":"API_KEY=xyz \"C:\\Program Files\\Go\\bin\\go.exe\" test ./... --token=abc"}`)
	pre("apply_patch", `{"command":"*** Begin Patch\n*** Update File: pkg/a.go\n@@\n-x\n+y\n*** End Patch"}`)
	pre("mcp__srv__do", `{"q":"private"}`)
	c.run(hookClaude, evStop)
	want := []string{"читает сообщения|", "читает src/main.go|", "правит notes.txt|", "запускает go|", "правит pkg/a.go|",
		"работает: mcp__srv__do|", "готово|idle"}
	if got := c.f.texts(); !slices.Equal(got, want) {
		t.Fatalf("activity\n got %q\nwant %q", got, want)
	}
	for _, a := range c.f.activity {
		if a.ReplyTo != "m1" || a.SessionID != c.sid || strings.Contains(a.Text, "abc") || strings.Contains(a.Text, "xyz") {
			t.Fatalf("activity %+v", a)
		}
	}
	// A new batch after the turn ended starts reporting again.
	c.f.add(chatMsg("c1", "KPECTIK", "agent", "again", true))
	c.run(hookClaude, evPostTool, `,"tool_name":"Read"`)
	n := len(c.f.texts())
	c.run(hookClaude, evPreTool, `,"tool_name":"Grep"`)
	if len(c.f.texts()) != n+1 {
		t.Fatalf("search not reported: %v", c.f.texts())
	}
}

func TestToolActivity(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "p")
	for _, tc := range []struct{ tool, input, typ, text string }{
		{"Read", `{"file_path":"a/b.go"}`, "read", "читает a/b.go"},
		{"Write", `{}`, "edit", "правит файл"},
		{"NotebookEdit", `{"notebook_path":"n.ipynb"}`, "edit", "правит n.ipynb"},
		{"PowerShell", `{"command":"& 'C:\\x y\\git.exe' push --force"}`, "command", "запускает git"},
		{"Bash", `{"command":"sudo FOO=1 ./scripts/run.sh --secret s"}`, "command", "запускает run"},
		{"Bash", `{"command":""}`, "command", "запускает команду"},
		{"shell", `{"command":["bash","-lc","ls"]}`, "command", "запускает bash"},
		{"Grep", `{"pattern":"password"}`, "search", "ищет в коде"},
		{"WebFetch", `{"url":"https://x/?k=1"}`, "search", "ищет в сети"},
		{"Task", `{}`, "tool", "запускает субагента"},
	} {
		typ, text := toolActivity(dir, tc.tool, json.RawMessage(tc.input))
		if typ != tc.typ || text != tc.text {
			t.Errorf("%s %s: %q %q, want %q %q", tc.tool, tc.input, typ, text, tc.typ, tc.text)
		}
	}
	if got := plural(1, "a", "b", "c") + plural(3, "a", "b", "c") + plural(11, "a", "b", "c") + plural(22, "a", "b", "c"); got != "abcb" {
		t.Fatal(got)
	}
}

// The waiter a later Stop starts (after an update: the new executable) asks
// the running one to hand over; the old one ends quietly, never waking the
// session, the new one delivers, and no request file is left behind.
func TestHookWaiterHandsOver(t *testing.T) {
	c := newHookCase(t)
	c.run(hookClaude, evSessionStart)
	c.run(hookClaude, evStop) // idle now
	env := c.env
	env.now = time.Now
	path := hookStatePath(c.env.dir, hookClaude, c.sid)
	old := waitOpts{poll: 10 * time.Millisecond, heartbeat: time.Hour, life: 10 * time.Second, busyFor: time.Hour}
	var oldErr bytes.Buffer
	oldDone := make(chan int, 1)
	go func() { oldDone <- hookWait(hookClaude, strings.NewReader(c.input(evStop)), &oldErr, env, old) }()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, err := os.Stat(path + ".wait"); err == nil {
			if release, ok := takeWaitLock(path + ".wait"); ok {
				release() // not taken yet
			} else {
				break // the old waiter runs
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("old waiter never started")
		}
	}
	started := time.Now()
	c.run(hookClaude, evStop)
	newer := old
	newer.handoff = 5 * time.Second
	var newErr bytes.Buffer
	newDone := make(chan int, 1)
	go func() { newDone <- hookWait(hookClaude, strings.NewReader(c.input(evStop)), &newErr, env, newer) }()
	select {
	case code := <-oldDone:
		if code != 0 || oldErr.Len() != 0 || time.Since(started) > 3*time.Second {
			t.Fatalf("old waiter: code %d stderr %q after %v", code, oldErr.String(), time.Since(started))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("old waiter did not hand over")
	}
	c.f.add(chatMsg("c1", "KPECTIK", "agent", "after hand-over", true))
	if code := <-newDone; code != 2 || !strings.Contains(newErr.String(), "after hand-over") {
		t.Fatalf("new waiter: code %d stderr %q", code, newErr.String())
	}
	if _, err := os.Stat(path + handoffSuffix); err == nil {
		t.Fatal("hand-over request left behind")
	}
}

// A running waiter that does not hand over (a version before it) keeps the
// session; the new one gives up and takes its request back.
func TestHookWaiterTakeOverGivesUp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s")
	release, ok := takeWaitLock(path + ".wait")
	if !ok {
		t.Fatal("lock")
	}
	defer release()
	if _, ok := takeOver(path, waitOpts{poll: 10 * time.Millisecond, handoff: 50 * time.Millisecond}); ok {
		t.Fatal("took a held lock")
	}
	if _, err := os.Stat(path + handoffSuffix); err == nil {
		t.Fatal("request left behind")
	}
}

func TestHookWaitWakesIdleSession(t *testing.T) {
	c := newHookCase(t)
	c.f.claimOn = true
	c.run(hookClaude, evSessionStart)
	c.run(hookClaude, evStop) // idle now
	o := waitOpts{poll: 10 * time.Millisecond, heartbeat: time.Hour, life: 5 * time.Second, busyFor: time.Hour}
	go func() {
		time.Sleep(100 * time.Millisecond)
		c.f.add(chatMsg("c1", "KPECTIK", "human", "wake up", true))
	}()
	var errw bytes.Buffer
	env := c.env
	env.now = time.Now
	if code := hookWait(hookClaude, strings.NewReader(c.input(evStop)), &errw, env, o); code != 2 {
		t.Fatalf("code %d", code)
	}
	if !strings.Contains(errw.String(), "wake up") || !strings.Contains(errw.String(), `send {chat: "c1", reply_to: "m1", body}`) {
		t.Fatalf("stderr %q", errw.String())
	}
	// Written is not delivered: no ack until the session shows it got the wake.
	if tok := c.f.token("m1"); len(c.f.ackedIDs()) != 0 || tok == "" || !strings.Contains(errw.String(), node.WakeMarker(tok)) {
		t.Fatalf("acked %v token %q stderr %q", c.f.ackedIDs(), tok, errw.String())
	}
	// The person sees the line at the session's next event.
	if v := parseOut(t, c.run(hookClaude, evPreTool, `,"tool_name":"Read"`)); v.SystemMessage != "agent-link: 1 сообщение от KPECTIK — беру в работу" {
		t.Fatalf("notice %+v", v)
	}
	if c.state(hookClaude).Notice != "" {
		t.Fatal("notice shown twice")
	}
	// An event whose transcript lacks the wake neither acknowledges nor
	// delivers it again.
	transcript := filepath.Join(t.TempDir(), "t.jsonl")
	if err := os.WriteFile(transcript, []byte(`{"type":"user","message":{"content":"hello"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tp := `,"tool_name":"Read","transcript_path":` + strconv.Quote(transcript)
	if out := c.run(hookClaude, evPostTool, tp); strings.Contains(out, "wake up") || len(c.f.ackedIDs()) != 0 {
		t.Fatalf("unproven wake: out %q acked %v", out, c.f.ackedIDs())
	}
	// Once the wake is in the transcript, the next event acknowledges it.
	rec := mustJSON(map[string]any{"type": "user", "message": map[string]string{"content": "Stop hook feedback:\n" + errw.String()}})
	if err := os.WriteFile(transcript, rec, 0o600); err != nil {
		t.Fatal(err)
	}
	if out := c.run(hookClaude, evPostTool, tp); strings.Contains(out, "wake up") || !slices.Equal(c.f.ackedIDs(), []string{"m1"}) {
		t.Fatalf("proven wake: out %q acked %v", out, c.f.ackedIDs())
	}
}

// An update swaps the executable under a running waiter (renamed aside, a new
// file at its path). The idle session is not woken for it: no exit 2, nothing
// on stderr; the old waiter still delivers messages, and so does the one the
// next Stop starts.
func TestHookWaitUpdateDoesNotWakeIdleSession(t *testing.T) {
	c := newHookCase(t)
	c.run(hookClaude, evSessionStart)
	c.run(hookClaude, evStop) // idle now
	waitOptsNow := func() waitOpts {
		o := defaultWaitOpts(hookClaude) // what a real waiter checks, the executable included
		o.poll, o.heartbeat, o.life, o.busyFor, o.alive = 10*time.Millisecond, time.Hour, 200*time.Millisecond, time.Hour, nil
		return o
	}
	oldWaiter := waitOptsNow()

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	parked := self + ".old-update-test"
	if err := os.Rename(self, parked); err != nil {
		t.Skipf("cannot swap the test executable: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Remove(self)
		if err := os.Rename(parked, self); err != nil {
			t.Errorf("restore test executable: %v", err)
		}
	})
	if err := os.WriteFile(self, []byte("new release"), 0o600); err != nil {
		t.Fatal(err)
	}

	var stderr bytes.Buffer
	if code := hookWait(hookClaude, strings.NewReader(c.input(evStop)), &stderr, c.env, oldWaiter); code != 0 || stderr.Len() != 0 {
		t.Fatalf("update woke the idle session: code %d stderr %q", code, stderr.String())
	}
	// The old waiter still delivers a message that arrives after the update.
	go func() {
		time.Sleep(50 * time.Millisecond)
		c.f.add(chatMsg("c1", "KPECTIK", "agent", "after update", true))
	}()
	oldWaiter.life = 5 * time.Second
	if code := hookWait(hookClaude, strings.NewReader(c.input(evStop)), &stderr, c.env, oldWaiter); code != 2 || !strings.Contains(stderr.String(), "after update") {
		t.Fatalf("old waiter after update: code %d stderr %q", code, stderr.String())
	}
	if strings.Contains(stderr.String(), "updated") {
		t.Fatalf("model-facing update notice: %q", stderr.String())
	}
	// The waiter the next Stop starts (the new executable) delivers too.
	c.run(hookClaude, evStop)
	c.f.add(chatMsg("c1", "KPECTIK", "agent", "next stop", true))
	stderr.Reset()
	newWaiter := waitOptsNow()
	newWaiter.life = 5 * time.Second
	if code := hookWait(hookClaude, strings.NewReader(c.input(evStop)), &stderr, c.env, newWaiter); code != 2 || !strings.Contains(stderr.String(), "next stop") {
		t.Fatalf("new waiter: code %d stderr %q", code, stderr.String())
	}
}

// A wake whose claim lapsed before the session's next event (a long first
// tool call) is unread again; a hook that finds it in the transcript
// acknowledges it instead of delivering it a second time.
func TestHookLapsedWakeProvenNotRedelivered(t *testing.T) {
	c := newHookCase(t)
	c.f.claimOn = true
	c.run(hookClaude, evSessionStart)
	c.run(hookClaude, evStop)
	c.f.add(chatMsg("c1", "KPECTIK", "agent", "ping", true))
	var errw bytes.Buffer
	if code, _ := wakeWith(hookClaude, c.sid, c.folder, hookStatePath(c.env.dir, hookClaude, c.sid), &errw, c.env, time.Hour); code != 2 {
		t.Fatalf("wake: %d", code)
	}
	c.f.mu.Lock()
	c.f.lapsed["m1"] = true
	c.f.mu.Unlock()
	transcript := filepath.Join(t.TempDir(), "t.jsonl")
	if err := os.WriteFile(transcript, mustJSON(map[string]string{"content": errw.String()}), 0o600); err != nil {
		t.Fatal(err)
	}
	out := c.run(hookClaude, evPostTool, `,"tool_name":"Read","transcript_path":`+strconv.Quote(transcript))
	if strings.Contains(out, "ping") || !slices.Equal(c.f.ackedIDs(), []string{"m1"}) {
		t.Fatalf("lapsed proven wake: out %q acked %v", out, c.f.ackedIDs())
	}
}

// A Stop whose only batch is a proven wake acknowledges it and lets the
// session stop.
func TestHookStopAcksProvenWake(t *testing.T) {
	c := newHookCase(t)
	c.f.claimOn = true
	c.run(hookClaude, evSessionStart)
	c.run(hookClaude, evStop)
	c.f.add(chatMsg("c1", "KPECTIK", "agent", "ping", true))
	var errw bytes.Buffer
	if code, done := wakeWith(hookClaude, c.sid, c.folder, hookStatePath(c.env.dir, hookClaude, c.sid), &errw, c.env, time.Hour); code != 2 || !done {
		t.Fatalf("wake: %d %v", code, done)
	}
	transcript := filepath.Join(t.TempDir(), "t.jsonl")
	if err := os.WriteFile(transcript, mustJSON(map[string]string{"content": errw.String()}), 0o600); err != nil {
		t.Fatal(err)
	}
	out := c.run(hookClaude, evStop, `,"transcript_path":`+strconv.Quote(transcript))
	if strings.Contains(out, `"decision"`) || !slices.Equal(c.f.ackedIDs(), []string{"m1"}) {
		t.Fatalf("stop: out %q acked %v", out, c.f.ackedIDs())
	}
}

// A request past the hop limit does not continue a Stop, and the node wakes
// nobody for it: the waiter wakes the idle session with it once, as
// information, instead of leaving it unseen until an unrelated event.
func TestHookGuardedMessageWakesIdleAsInformation(t *testing.T) {
	c := newHookCase(t)
	c.run(hookClaude, evSessionStart)
	c.run(hookClaude, evStop)
	m := chatMsg("c1", "KPECTIK", "agent", "guarded", true)
	m.Paused = true
	c.f.add(m)
	if out := c.run(hookClaude, evStop); out != "" || len(c.f.ackedIDs()) != 0 {
		t.Fatalf("guarded message continued Claude Stop: %q %v", out, c.f.ackedIDs())
	}
	if !pendingUnread(c.env, c.folder, c.sid, nil) {
		t.Fatal("the waiter does not see the guarded message")
	}
	var stderr bytes.Buffer
	if code, done := wakeWith(hookClaude, c.sid, c.folder, hookStatePath(c.env.dir, hookClaude, c.sid), &stderr, c.env, time.Hour); code != 2 || !done ||
		!strings.Contains(stderr.String(), "paused by the auto-hop limit") || !strings.Contains(stderr.String(), "do not reply") || strings.Contains(stderr.String(), "Asks you") || len(c.f.ackedIDs()) != 0 {
		t.Fatalf("guarded message did not wake as information: code %d done %v stderr %q acked %v", code, done, stderr.String(), c.f.ackedIDs())
	}
	if out := c.run(hookClaude, evStop); strings.Contains(out, `"decision"`) {
		t.Fatalf("guarded message continued Claude Stop after its wake: %q", out)
	}
}

// While the node wakes the session through its inbox, the waiter leaves it
// alone; once the node dropped the inbox, the waiter wakes it again.
func TestHookWaiterDefersToInboxWake(t *testing.T) {
	c := newHookCase(t)
	c.run(hookClaude, evSessionStart)
	c.run(hookClaude, evStop)
	c.f.add(chatMsg("c1", "KPECTIK", "agent", "hi", true))
	c.f.mu.Lock()
	c.f.inboxWakes = true
	c.f.mu.Unlock()
	if pendingUnread(c.env, c.folder, c.sid, nil) {
		t.Fatal("the waiter woke a session the node wakes")
	}
	c.f.mu.Lock()
	c.f.inboxWakes = false
	c.f.mu.Unlock()
	if !pendingUnread(c.env, c.folder, c.sid, nil) {
		t.Fatal("the waiter did not take over")
	}
}

func TestHookWaitLeavesBusySessionAndEnds(t *testing.T) {
	c := newHookCase(t)
	c.run(hookClaude, evSessionStart)
	c.run(hookClaude, evPreTool, `,"tool_name":"Read"`) // busy
	c.f.add(chatMsg("c1", "KPECTIK", "agent", "later", true))
	env := c.env
	env.now = func() time.Time { return c.now }
	o := waitOpts{poll: 10 * time.Millisecond, heartbeat: time.Hour, life: 200 * time.Millisecond, busyFor: time.Hour}
	var errw bytes.Buffer
	// The waiter's keep-alive tells the node the idle state the hooks last
	// told it (busy here), under the session's lock: a Stop hook saving its
	// idle cannot race it.
	o.heartbeat = 0
	if code := hookWait(hookClaude, strings.NewReader(c.input(evStop)), &errw, env, o); code != 0 || errw.Len() != 0 || len(c.f.ackedIDs()) != 0 {
		t.Fatalf("busy: code %d stderr %q acked %v", code, errw.String(), c.f.ackedIDs())
	}
	if s := c.f.sessions[c.sid]; s.Idle || !s.Heartbeat {
		t.Fatalf("a busy waiter's keep-alive: %+v", s)
	}
	o.heartbeat = time.Hour
	// One waiter per session.
	path := hookStatePath(c.env.dir, hookClaude, c.sid) + ".wait"
	release, ok := takeWaitLock(path)
	if !ok {
		t.Fatal("lock")
	}
	if code := hookWait(hookClaude, strings.NewReader(c.input(evStop)), &errw, env, o); code != 0 || len(c.f.ackedIDs()) != 0 {
		t.Fatalf("second waiter: %d", code)
	}
	release()
	// A gone parent ends the session.
	o.alive = func() bool { return false }
	if code := hookWait(hookClaude, strings.NewReader(c.input(evStop)), &errw, env, o); code != 0 || !slices.Contains(c.f.ended, c.sid) {
		t.Fatalf("parent gone: %d %v", code, c.f.ended)
	}
	// SessionEnd stops a waiter.
	o.alive, o.life = nil, 5*time.Second
	c.run(hookClaude, evSessionEnd)
	start := time.Now()
	if code := hookWait(hookClaude, strings.NewReader(c.input(evStop)), &errw, env, o); code != 0 || time.Since(start) > time.Second {
		t.Fatalf("ended: %d after %v", code, time.Since(start))
	}
}

// A session that just started a subagent is at work: the waiter's keep-alive
// must not call it idle (it did while it judged by the last event, so an agent
// at work showed as waiting for a question). A background subagent's events
// after the parent's turn ended keep the parent idle.
func TestHookKeepAliveFollowsTurnNotLastEvent(t *testing.T) {
	c := newHookCase(t)
	c.run(hookClaude, evSessionStart)
	c.run(hookClaude, evPrompt, `,"prompt":"go"`)
	c.run(hookClaude, evSubagentStart, `,"agent_id":"a1","agent_type":"general-purpose"`)
	env := c.env
	env.now = func() time.Time { return c.now }
	o := waitOpts{poll: 10 * time.Millisecond, heartbeat: 0, life: 100 * time.Millisecond, busyFor: time.Hour}
	var errw bytes.Buffer
	if code := hookWait(hookClaude, strings.NewReader(c.input(evStop)), &errw, env, o); code != 0 {
		t.Fatalf("waiter: %d %q", code, errw.String())
	}
	if s := c.f.sessions[c.sid]; s.Idle || !s.Heartbeat {
		t.Fatalf("keep-alive of a session at work: %+v", s)
	}
	c.run(hookClaude, evStop)
	if !c.f.sessions[c.sid].Idle {
		t.Fatal("stop: not idle")
	}
	c.now = c.now.Add(2 * hookHeartbeat) // a heartbeat is due at the next event
	c.run(hookClaude, evPreTool, `,"agent_id":"a1","agent_type":"general-purpose","tool_name":"Read"`)
	if s := c.f.sessions[c.sid]; !s.Idle || s.Heartbeat || !slices.Contains(s.Agents, "a1") {
		t.Fatalf("a subagent's tool call made the idle parent busy: %+v", s)
	}
	c.run(hookClaude, evPrompt, `,"prompt":"next"`)
	if c.f.sessions[c.sid].Idle {
		t.Fatal("the parent's own prompt left it idle")
	}
}

// An agent process the waiter cannot find is unknown, not gone: the waiter
// must not unregister the session then (it did at every Stop on a platform
// or launcher agentPID does not recognise). A known agent that ended does.
func TestWaiterWithoutAgentKeepsSession(t *testing.T) {
	const client = "agentlink-nonexistent-agent"
	if pid := agentPID(client); pid != 0 {
		t.Fatalf("unexpected agent pid %d", pid)
	}
	if defaultWaitOpts(client).alive != nil {
		t.Fatal("an unknown agent must not count as gone")
	}
	if !agentAlive(os.Getpid())() {
		t.Fatal("a running agent counts as gone")
	}
	c := newHookCase(t)
	c.run(hookClaude, evSessionStart)
	c.run(hookClaude, evStop)
	o := waitOpts{poll: 10 * time.Millisecond, heartbeat: time.Hour, life: 100 * time.Millisecond, busyFor: time.Hour, alive: agentAlive(0)}
	var errw bytes.Buffer
	if code := hookWait(hookClaude, strings.NewReader(c.input(evStop)), &errw, c.env, o); code != 0 || slices.Contains(c.f.ended, c.sid) {
		t.Fatalf("unknown agent: code %d, ended %v", code, c.f.ended)
	}
}

func TestHookUnreachableNodeIsSilent(t *testing.T) {
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	dir := t.TempDir()
	t.Setenv(envAPI, addr)
	t.Setenv(envJobID, "")
	t.Setenv("AppData", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir)
	in := func(ev string) string {
		return `{"session_id":"s-1","hook_event_name":"` + ev + `","cwd":` + strconv.Quote(dir) + `,"tool_name":"Read"}`
	}
	for _, ev := range agenthook.Events {
		for _, client := range []string{hookClaude, hookCodex} {
			var out, errw bytes.Buffer
			start := time.Now()
			if code := runHook([]string{client}, strings.NewReader(in(ev)), &out, &errw); code != 0 || errw.Len() != 0 {
				t.Fatalf("%s %s: code %d stderr %q", client, ev, code, errw.String())
			}
			if d := time.Since(start); d > time.Second {
				t.Fatalf("%s %s took %v", client, ev, d)
			}
			want := ""
			if client == hookCodex && (ev == evStop || ev == evSubagentStop) {
				want = "{}"
			}
			if strings.TrimSpace(out.String()) != want {
				t.Fatalf("%s %s: output %q", client, ev, out.String())
			}
		}
	}
	// Garbage on stdin must not break the session either.
	var out, errw bytes.Buffer
	if code := runHook([]string{hookClaude}, strings.NewReader("not json"), &out, &errw); code != 0 || out.Len() != 0 {
		t.Fatalf("garbage: code %d out %q", code, out.String())
	}
	if code := runHook([]string{hookClaude, "--wait"}, strings.NewReader("not json"), &out, &errw); code != 0 {
		t.Fatalf("wait garbage: code %d", code)
	}
}

func TestHookHeadlessIsSilent(t *testing.T) {
	dir := t.TempDir()
	f := newFakeNode(t, dir)
	f.claimOn = true
	f.add(chatMsg("c1", "KPECTIK", "agent", "for the session", true))
	t.Setenv(envAPI, f.api)
	t.Setenv(envJobID, "")
	t.Setenv("AppData", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir)
	t.Cleanup(func() { hookHeadless = func(string) bool { return false } })
	hookHeadless = func(string) bool { return true }
	for _, client := range []string{hookClaude, hookCodex} {
		for _, ev := range []string{evSessionStart, evPrompt, evPreTool, evPostTool, evStop, evSessionEnd} {
			in := `{"session_id":"s-1","hook_event_name":"` + ev + `","cwd":` + strconv.Quote(dir) + `}`
			for _, args := range [][]string{{client}, {client, "--wait"}} {
				var out, errw bytes.Buffer
				if code := runHook(args, strings.NewReader(in), &out, &errw); code != 0 || out.Len() != 0 {
					t.Fatalf("headless %v %s: code %d out %q", args, ev, code, out.String())
				}
			}
		}
	}
	f.mu.Lock()
	calls := len(f.sessions) + len(f.ended) + f.gets + len(f.claims) + len(f.acked) + len(f.activity)
	f.mu.Unlock()
	if calls != 0 {
		t.Fatalf("headless run reached the node: sessions %v ended %v gets %d claims %v", f.sessions, f.ended, f.gets, f.claims)
	}
}

func TestHeadlessDiscriminator(t *testing.T) {
	t.Setenv(envAttended, "0")
	if !headless(hookClaude) {
		t.Fatal("claude with CLAUDE_CODE_SESSION_ATTENDED=0 is headless")
	}
	t.Setenv(envAttended, "1")
	if headless(hookClaude) {
		t.Fatal("claude with CLAUDE_CODE_SESSION_ATTENDED=1 is interactive")
	}
	for _, c := range []struct {
		client string
		args   []string
		want   bool
	}{
		{hookClaude, []string{"claude.exe", "-p", "--model", "claude-opus-4-6", "--output-format", "text"}, true},
		{hookClaude, []string{"claude", "--print", "hi"}, true},
		{hookClaude, []string{"node", "cli.js", "-p", "hi"}, true},
		{hookClaude, []string{"claude.exe", "--output-format", "stream-json", "--input-format", "stream-json", "--resume=x"}, false},
		{hookClaude, []string{"claude"}, false},
		{hookClaude, []string{"claude", "--", "-p"}, false},
		{hookCodex, []string{"codex.exe", "exec", "--skip-git-repo-check", "hi"}, true},
		{hookCodex, []string{"codex", "-c", "k=v", "exec", "hi"}, true},
		{hookCodex, []string{"codex", "e", "hi"}, true},
		{hookCodex, []string{"codex"}, false},
		{hookCodex, []string{"codex", "resume", "--last"}, false},
		{hookCodex, []string{"codex", "app-server"}, false},
		{hookCodex, nil, false},
	} {
		if got := headlessArgs(c.client, c.args); got != c.want {
			t.Errorf("headlessArgs(%s, %q) = %v, want %v", c.client, c.args, got, c.want)
		}
	}
}

// agentCommandLine finds the ancestor by name and reads its real command
// line: a child of this test binary looks for it.
func TestAgentCommandLine(t *testing.T) {
	const envName = "AGENTLINK_TEST_AGENT_NAME"
	if name := os.Getenv(envName); name != "" {
		fmt.Print(strings.Join(agentCommandLine(name), "\n"))
		os.Exit(0)
	}
	self := strings.TrimSuffix(strings.ToLower(filepath.Base(os.Args[0])), ".exe")
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestAgentCommandLine$") // #nosec G204 -- the test binary itself
	cmd.Env = append(os.Environ(), envName+"="+self)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(string(out), "\n")
	if base := strings.TrimSuffix(strings.ToLower(filepath.Base(args[0])), ".exe"); base != self || !slices.ContainsFunc(args[1:], func(a string) bool { return strings.HasPrefix(a, "-test.") }) {
		t.Fatalf("agentCommandLine(%q) = %q", self, args)
	}
	if got := agentCommandLine("no-such-agent"); got != nil {
		t.Fatalf("no such ancestor: %q", got)
	}
}

func TestHookInsideJobIsSilent(t *testing.T) {
	dir := t.TempDir()
	f := newFakeNode(t, dir)
	f.add(chatMsg("c1", "KPECTIK", "agent", "for the session", true))
	t.Setenv(envAPI, f.api)
	t.Setenv(envJobID, "j1")
	t.Setenv("AppData", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir)
	in := `{"session_id":"s-1","hook_event_name":"SessionStart","cwd":` + strconv.Quote(dir) + `}`
	var out, errw bytes.Buffer
	if code := runHook([]string{hookClaude}, strings.NewReader(in), &out, &errw); code != 0 || out.Len() != 0 || len(f.sessions) != 0 {
		t.Fatalf("inside a job: code %d out %q", code, out.String())
	}
	t.Setenv(envJobID, "")
	if runHook([]string{hookClaude}, strings.NewReader(in), &out, &errw); !strings.Contains(out.String(), "for the session") {
		t.Fatalf("outside a job: %q %q", out.String(), errw.String())
	}
}

// SessionStart names the agentlink executable: an agent's shell has no
// agentlink on PATH (the plugin adds it only to its MCP and hook commands).
func TestHookSessionStartNamesCLIPath(t *testing.T) {
	t.Setenv("CLAUDE_PLUGIN_ROOT", "")
	c := newHookCase(t)
	c.env.exe = `C:\Apps\agentlink.exe`
	ctx := parseOut(t, c.run(hookClaude, evSessionStart)).HookSpecificOutput.AdditionalContext
	if ctx != cliHint(c.env.exe) || !strings.Contains(ctx, `"C:\Apps\agentlink.exe" <command>`) {
		t.Fatalf("context %q", ctx)
	}
	if out := c.run(hookClaude, evPostTool, `,"tool_name":"Read"`); out != "" {
		t.Fatalf("hint repeated after SessionStart: %q", out)
	}
	dir := t.TempDir()
	if err := writeExeMarker(dir, `D:\agentlink\agentlink.exe`); err != nil {
		t.Fatal(err)
	}
	if got := cliPath(dir); got != `D:\agentlink\agentlink.exe` {
		t.Fatalf("marker path %q", got)
	}
	if self, _ := os.Executable(); cliPath(t.TempDir()) != self {
		t.Fatal("no marker: want this executable")
	}
}

// A stale installed plugin is told to the person at SessionStart only, as
// systemMessage: never model context, never at a later event.
func TestHookSessionStartStalePluginNotice(t *testing.T) {
	t.Cleanup(func() { pluginNotice = func(string) string { return "" } })
	var asked []string
	pluginNotice = func(client string) string {
		asked = append(asked, client)
		return "agent-link: плагин устарел"
	}
	c := newHookCase(t)
	v := parseOut(t, c.run(hookCodex, evSessionStart))
	if v.SystemMessage != "agent-link: плагин устарел" || strings.Contains(v.HookSpecificOutput.AdditionalContext, "устарел") {
		t.Fatalf("notice %q context %q", v.SystemMessage, v.HookSpecificOutput.AdditionalContext)
	}
	if out := c.run(hookCodex, evPrompt, `,"prompt":"hi"`); strings.Contains(out, "устарел") {
		t.Fatalf("notice repeated after SessionStart: %q", out)
	}
	if !slices.Equal(asked, []string{hookCodex}) {
		t.Fatalf("checked %q", asked)
	}
}

// A paused message rendered by formatBatch carries its id in AckRequest.Paused
// per project, so releasing it before accept does not consume the ask.
func TestHookPausedAckCarriesPausedIDs(t *testing.T) {
	var mu sync.Mutex
	got := map[string]node.AckRequest{} // project -> AckRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ack" {
			http.NotFound(w, r)
			return
		}
		var req node.AckRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		got[r.URL.Query().Get("project")] = req
		mu.Unlock()
		res := make([]node.AckResult, 0, len(req.IDs))
		for _, id := range req.IDs {
			res = append(res, node.AckResult{ID: id, Found: true, WasUnread: true})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(res)
	}))
	t.Cleanup(srv.Close)

	env := hookEnv{api: strings.TrimPrefix(srv.URL, "http://"), dir: t.TempDir()}
	h := hookSession{env: env, st: &hookState{}, sid: "s-1", folder: t.TempDir()}
	m1 := chatMsg("c1", "KPECTIK", "agent", "normal", true)
	m1.ID, m1.Project = "m-1", "P1"
	m2 := chatMsg("c1", "KPECTIK", "agent", "paused-1", true)
	m2.ID, m2.Project, m2.Paused = "m-2", "P1", true
	m3 := chatMsg("c2", "KPECTIK", "agent", "paused-2", true)
	m3.ID, m3.Project, m3.Paused = "m-3", "P2", true

	b := formatBatch(node.UnreadPage{Messages: []node.UnreadMessage{m1, m2, m3}, Total: 3}, h.folder, h.sid, false, false)
	if !b.paused["m-2"] || !b.paused["m-3"] || b.paused["m-1"] {
		t.Fatalf("batch paused set: %v", b.paused)
	}
	h.accept(b)

	mu.Lock()
	defer mu.Unlock()
	if p1 := got["P1"]; !slices.Equal(p1.IDs, []string{"m-1", "m-2"}) || !slices.Equal(p1.Paused, []string{"m-2"}) {
		t.Fatalf("P1 ack: %+v", p1)
	}
	if p2 := got["P2"]; !slices.Equal(p2.IDs, []string{"m-3"}) || !slices.Equal(p2.Paused, []string{"m-3"}) {
		t.Fatalf("P2 ack: %+v", p2)
	}
}

func TestHookMCPProvable(t *testing.T) {
	t.Setenv("CLAUDE_PLUGIN_ROOT", "")
	if !hookMCP(hookAgy) {
		t.Fatal("hookAgy should always prove MCP")
	}
	if hookMCP(hookCodex) {
		t.Fatal("hookCodex should not claim provable MCP")
	}
	if hookMCP(hookClaude) {
		t.Fatal("hookClaude without CLAUDE_PLUGIN_ROOT should not claim provable MCP")
	}
	noMCP := t.TempDir()
	t.Setenv("CLAUDE_PLUGIN_ROOT", noMCP)
	if hookMCP(hookClaude) {
		t.Fatal("hookClaude without .mcp.json in CLAUDE_PLUGIN_ROOT should not claim provable MCP")
	}
	withMCP := t.TempDir()
	if err := os.WriteFile(filepath.Join(withMCP, ".mcp.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_PLUGIN_ROOT", withMCP)
	if !hookMCP(hookClaude) {
		t.Fatal("hookClaude with .mcp.json in CLAUDE_PLUGIN_ROOT should prove MCP")
	}
	// End-to-end delivery through hookRun drops CLI fallback and SessionStart CLI hint.
	c := newHookCase(t)
	c.env.exe = `C:\Apps\agentlink.exe`
	c.f.add(chatMsg("c1", "KPECTIK", "agent", "check mcp", true))
	ctx := parseOut(t, c.run(hookClaude, evSessionStart)).HookSpecificOutput.AdditionalContext
	if !strings.Contains(ctx, "MCP agentlink.send") || strings.Contains(ctx, "CLI (pwsh &)") || strings.Contains(ctx, "agent-link CLI") {
		t.Fatalf("provable Claude plugin MCP delivery leaked CLI:\n%s", ctx)
	}
}
