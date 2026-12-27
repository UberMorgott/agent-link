package app

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/UberMorgott/agent-link/internal/config"
	"github.com/UberMorgott/agent-link/internal/node"
	"github.com/UberMorgott/agent-link/internal/settings"
)

// freeAddr is a loopback address whose port was free a moment ago.
func freeAddr(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// pairApps starts alice and bob, both in the legacy network and in project
// p; bob dials alice. Alice keeps p's folder, bob binds one of his own.
func pairApps(t *testing.T, p settings.ProjectBinding, more ...settings.ProjectBinding) (alice, bob *App) {
	t.Helper()
	return pairAppsWith(t, nil, p, more...)
}

// pairAppsWith is pairApps with setup run on alice before she starts: what
// her loops read from their first moment (the launcher) is set there, never
// on the started app.
func pairAppsWith(t *testing.T, setup func(*App), p settings.ProjectBinding, more ...settings.ProjectBinding) (alice, bob *App) {
	t.Helper()
	const code = "K7Q2-MXPA-4RTB"
	addr := freeAddr(t)
	var pre []func(*App)
	if setup != nil {
		pre = append(pre, setup)
	}
	alice = startApp(t, settings.Settings{Code: code, Listen: addr, Bindings: append([]settings.ProjectBinding{p}, more...)}, pre...)
	pb := p
	pb.Dir, pb.Peers = t.TempDir(), []string{addr}
	bob = startApp(t, settings.Settings{Node: "bob", Code: code, Peers: []config.Peer{{Addr: addr}}, Bindings: []settings.ProjectBinding{pb}})
	eventuallyLong(t, "alice and bob connected", func() bool {
		has := func(a *App, peer string) bool {
			a.mu.Lock()
			defer a.mu.Unlock()
			return a.n.Connected(peer) && a.projects[p.ID].n.Connected(peer)
		}
		return has(alice, "bob") && has(bob, "alice") // each side registers the session by itself
	})
	return alice, bob
}

func TestNetworkHookUnreadSurvivesLocalDiscussionInSameFolder(t *testing.T) {
	p := newBinding(t, t.TempDir())
	alice, bob := pairAppsWith(t, func(a *App) { a.Launcher = &seatRunner{} }, p)
	srv := httptest.NewServer(alice.Handler())
	defer srv.Close()
	session := node.SessionRequest{SessionID: "claude-interactive", Provider: node.ProviderClaude, Folder: p.Dir}
	if code, body := call(t, srv, http.MethodPost, "/sessions", jsonOf(t, session)); code != http.StatusOK {
		t.Fatalf("register network session: %d %s", code, body)
	}
	if code, body := call(t, srv, http.MethodPost, "/discuss", jsonOf(t, map[string]string{
		"folder": p.Dir, "provider": node.ProviderCodex, "source": node.ProviderClaude,
		"session_id": session.SessionID, "body": "Ask private Codex",
	})); code != http.StatusOK {
		t.Fatalf("discuss: %d %s", code, body)
	}
	if code, body := call(t, srv, http.MethodPost, "/sessions", jsonOf(t, session)); code != http.StatusOK {
		t.Fatalf("network hook heartbeat after discuss: %d %s", code, body)
	}
	chat, err := bob.projects[p.ID].n.NewProjectChat([]string{"alice"})
	if err != nil {
		t.Fatal(err)
	}
	message, err := bob.projects[p.ID].n.SendRequest(node.SendRequest{ChatID: chat.ID, Body: "Network question",
		Ask: []string{"alice"}, AuthorKind: node.AuthorHuman})
	if err != nil {
		t.Fatal(err)
	}
	arrived := false
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		page, _ := alice.projects[p.ID].n.UnreadFor("", session.SessionID, "", 10)
		if slices.ContainsFunc(page.Messages, func(m node.UnreadMessage) bool { return m.ID == message.ID }) {
			arrived = true
			break
		}
	}
	if !arrived {
		page, _ := alice.projects[p.ID].n.UnreadFor("", session.SessionID, "", 10)
		msgs, _ := alice.projects[p.ID].n.ChatMessages(chat.ID, 0, 0, 10)
		t.Fatalf("network question not in session unread: page=%+v chat=%+v sessions=%+v", page, msgs, alice.projects[p.ID].n.Sessions())
	}
	path := "/unread?folder=" + url.QueryEscape(p.Dir) + "&session=" + session.SessionID + "&agent=1"
	code, body := call(t, srv, http.MethodGet, path, "")
	if code != http.StatusOK || !strings.Contains(body, message.ID) {
		t.Fatalf("network unread routed to local chat: %d %s", code, body)
	}
	for _, b := range alice.Settings().Bindings {
		if b.ScopeOf() == settings.ProjectScopeLocal && len(alice.projects[b.ID].n.Sessions()) != 0 {
			t.Fatal("external network hook session was registered in the local project")
		}
	}
}

// One folder bound to a network project and to its private local chat, two
// interactive sessions registered in the network project, both asking the
// same local seat: each gets its own seat reply (never the other's), both
// hear the network message but only one takes it, and every message is
// claimed and acknowledged once, in its own project.
func TestOriginRoutingAcrossNetworkAndLocalProject(t *testing.T) {
	p := newBinding(t, t.TempDir())
	alice, bob := pairAppsWith(t, func(a *App) { a.Launcher = &seatRunner{} }, p)
	srv := httptest.NewServer(alice.Handler())
	defer srv.Close()
	sids := []string{"claude-one", "claude-two"}
	var asks []discussResultAPI
	for _, sid := range sids {
		session := node.SessionRequest{SessionID: sid, Provider: node.ProviderClaude, Folder: p.Dir}
		if code, body := call(t, srv, http.MethodPost, "/sessions", jsonOf(t, session)); code != http.StatusOK {
			t.Fatalf("register %s: %d %s", sid, code, body)
		}
		// shared: both ask in the folder's project chat (by default each asks in its own).
		code, body := call(t, srv, http.MethodPost, "/discuss", jsonOf(t, map[string]any{
			"folder": p.Dir, "provider": node.ProviderCodex, "source": node.ProviderClaude, "session_id": sid, "body": "question of " + sid,
			"shared": true,
		}))
		var ask discussResultAPI
		if code != http.StatusOK || json.Unmarshal([]byte(body), &ask) != nil {
			t.Fatalf("discuss %s: %d %s", sid, code, body)
		}
		asks = append(asks, ask)
	}
	local := alice.projects[asks[0].Project].n
	if asks[0].Project == p.ID || asks[1].Chat != asks[0].Chat || asks[1].Seat != asks[0].Seat {
		t.Fatalf("both asks not in one local chat and seat: %+v", asks)
	}
	eventuallyApp(t, "seat setup", func() bool {
		for _, s := range local.Seats() {
			if s.SessionID == "" || s.LastTurn.IsZero() || s.Status == node.SeatRunning {
				return false
			}
		}
		return true
	})
	var replies []node.Message
	for _, ask := range asks {
		m, err := local.SendRequest(node.SendRequest{ChatID: ask.Chat, ReplyTo: ask.ID, Body: "answer to " + ask.ID,
			Seat: ask.Seat, AuthorKind: node.AuthorAgent})
		if err != nil {
			t.Fatal(err)
		}
		replies = append(replies, m)
	}
	chat, err := bob.projects[p.ID].n.NewProjectChat([]string{"alice"})
	if err != nil {
		t.Fatal(err)
	}
	network, err := bob.projects[p.ID].n.SendRequest(node.SendRequest{ChatID: chat.ID, Body: "Network question",
		Ask: []string{"alice"}, AuthorKind: node.AuthorHuman})
	if err != nil {
		t.Fatal(err)
	}
	unread := func(sid string) map[string]string {
		t.Helper()
		code, body := call(t, srv, http.MethodGet, "/unread?"+url.Values{"folder": {p.Dir}, "session": {sid}}.Encode(), "")
		var page node.UnreadPage
		if code != http.StatusOK || json.Unmarshal([]byte(body), &page) != nil {
			t.Fatalf("unread %s: %d %s", sid, code, body)
		}
		out := map[string]string{}
		for _, m := range page.Messages {
			out[m.ID] = m.Project
		}
		return out
	}
	eventuallyLong(t, "network question at alice", func() bool { _, ok := unread(sids[0])[network.ID]; return ok })
	for i, sid := range sids {
		got := unread(sid)
		if got[replies[i].ID] != asks[i].Project || got[network.ID] != p.ID {
			t.Fatalf("%s unread: %v", sid, got)
		}
		if _, ok := got[replies[1-i].ID]; ok {
			t.Fatalf("%s sees the other session's reply: %v", sid, got)
		}
	}
	claim := func(project, sid string, ids ...string) []string {
		t.Helper()
		path := "/claim"
		if project != "" {
			path += "?project=" + project
		}
		code, body := call(t, srv, http.MethodPost, path, jsonOf(t, node.ClaimRequest{IDs: ids, SessionID: sid, Folder: p.Dir}))
		var granted []string
		if code != http.StatusOK || json.Unmarshal([]byte(body), &granted) != nil {
			t.Fatalf("claim %v by %s: %d %s", ids, sid, code, body)
		}
		return granted
	}
	if g := claim(asks[0].Project, sids[1], replies[0].ID); len(g) != 0 {
		t.Fatalf("the other session claimed a reply: %v", g)
	}
	if g := claim(asks[0].Project, sids[0], replies[0].ID); !slices.Equal(g, []string{replies[0].ID}) {
		t.Fatalf("own reply claim: %v", g)
	}
	// An older hook claims without a project: each id in its own context.
	if g := claim("", sids[1], replies[1].ID, network.ID); !slices.Equal(slices.Sorted(slices.Values(g)), slices.Sorted(slices.Values([]string{replies[1].ID, network.ID}))) {
		t.Fatalf("claim across contexts: %v", g)
	}
	if g := claim(p.ID, sids[0], network.ID); len(g) != 0 {
		t.Fatalf("network message granted twice: %v", g)
	}
	ack := func(project, sid string, ids ...string) []node.AckResult {
		t.Helper()
		path := "/ack"
		if project != "" {
			path += "?project=" + project
		}
		code, body := call(t, srv, http.MethodPost, path, jsonOf(t, node.AckRequest{IDs: ids, SessionID: sid}))
		var res []node.AckResult
		if code != http.StatusOK || json.Unmarshal([]byte(body), &res) != nil {
			t.Fatalf("ack %v: %d %s", ids, code, body)
		}
		return res
	}
	if res := ack(asks[0].Project, sids[0], replies[0].ID); len(res) != 1 || !res[0].Found || !res[0].WasUnread {
		t.Fatalf("ack in the local project: %+v", res)
	}
	if res := ack("", sids[1], replies[1].ID, network.ID); len(res) != 2 || !res[0].WasUnread || !res[1].WasUnread {
		t.Fatalf("id-only ack across contexts: %+v", res)
	}
	if res := ack(asks[0].Project, sids[0], replies[0].ID); len(res) != 1 || res[0].WasUnread {
		t.Fatalf("acknowledged twice: %+v", res)
	}
	for _, sid := range sids {
		if got := unread(sid); len(got) != 0 {
			t.Fatalf("%s still has unread: %v", sid, got)
		}
	}
	// The asking session reports its work on the reply in the local chat,
	// though registered in the network project; a stranger may not.
	activity := func(sid string) int {
		code, _ := call(t, srv, http.MethodPost, "/chats/"+asks[0].Chat+"/activity",
			jsonOf(t, node.ActivityRequest{SessionID: sid, ReplyTo: replies[0].ID, Type: "read", Text: "читает"}))
		return code
	}
	if code := activity(sids[0]); code != http.StatusOK {
		t.Fatalf("origin session activity in the local chat: %d", code)
	}
	if code := activity("claude-stranger"); code != http.StatusNotFound {
		t.Fatalf("stranger activity in the local chat: %d", code)
	}
	for _, b := range alice.Settings().Bindings {
		if b.ScopeOf() == settings.ProjectScopeLocal && len(alice.projects[b.ID].n.Sessions()) != 0 {
			t.Fatal("external network hook session was registered in the local project")
		}
	}
}

// A direct discuss wait hands the seat's reply over without reading it: only
// the caller that decoded it acknowledges it (discussMessage), so a reply a
// timed-out or failed caller never got stays unread for the session's hooks.
func TestDiscussReplyWaitKeepsReplyUnread(t *testing.T) {
	h, n, ask, reply := discussReplyFixture(t)
	path := "/discuss/reply?" + url.Values{"project": {ask.Project}, "chat": {ask.Chat}, "id": {ask.ID}, "seat": {ask.Seat},
		"timeout": {"2s"}, "client_ack": {"1"}}.Encode()
	if code, body := h.do(t, http.MethodGet, path, "", nil); code != http.StatusOK || !strings.Contains(body, reply.ID) {
		t.Fatalf("reply wait: %d %s", code, body)
	}
	if p, _ := n.UnreadFor("", "claude-ext", "", 10); p.Total != 1 {
		t.Fatalf("reply read before the caller got it: %+v", p)
	}
	// The caller's ack (its project, as discussMessage sends it) reads it.
	if code, body := h.do(t, http.MethodPost, "/ack?project="+ask.Project,
		jsonOf(t, node.AckRequest{IDs: []string{reply.ID}, SessionID: "claude-ext"}), nil); code != http.StatusOK || !strings.Contains(body, `"was_unread":true`) {
		t.Fatalf("caller ack: %d %s", code, body)
	}
	if p, _ := n.UnreadFor("", "claude-ext", "", 10); p.Total != 0 {
		t.Fatalf("reply unread after the caller's ack: %+v", p)
	}
}

// A caller without client_ack (a client before v0.6.30, whose MCP server
// outlives an update) never acknowledges the reply itself: the wait reads it,
// so the session's hooks do not deliver it a second time.
func TestDiscussReplyWaitReadsReplyForLegacyCaller(t *testing.T) {
	h, n, ask, reply := discussReplyFixture(t)
	path := "/discuss/reply?" + url.Values{"project": {ask.Project}, "chat": {ask.Chat}, "id": {ask.ID}, "seat": {ask.Seat}, "timeout": {"2s"}}.Encode()
	if code, body := h.do(t, http.MethodGet, path, "", nil); code != http.StatusOK || !strings.Contains(body, reply.ID) {
		t.Fatalf("reply wait: %d %s", code, body)
	}
	if p, _ := n.UnreadFor("", "claude-ext", "", 10); p.Total != 0 {
		t.Fatalf("legacy caller's reply delivered again: %+v", p)
	}
}

// A subagent's discuss whose wait timed out (as discussMessage waits, CLI and
// MCP alike) is abandoned by the node: the late reply stays in history, unread
// for no session, so neither the subagent's nor its parent's hooks get it
// (#34). A wait the caller cancelled abandons nothing.
func TestDiscussTimeoutAbandonsLateReply(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &seatRunner{} })
	dir := t.TempDir()
	ask := func() discussResultAPI {
		t.Helper()
		code, raw := h.do(t, http.MethodPost, "/discuss", jsonOf(t, map[string]string{
			"folder": dir, "provider": node.ProviderCodex, "source": node.ProviderClaude, "session_id": "claude-ext",
			"agent_id": "a1", "agent_type": "Explore", "body": "question",
		}), nil)
		var res discussResultAPI
		if code != http.StatusOK || json.Unmarshal([]byte(raw), &res) != nil {
			t.Fatalf("discuss: %d %s", code, raw)
		}
		return res
	}
	wait := func(ctx context.Context, q discussResultAPI, timeout string) (int, error) {
		path := "/discuss/reply?" + url.Values{"project": {q.Project}, "chat": {q.Chat}, "id": {q.ID}, "seat": {q.Seat},
			"timeout": {timeout}, "client_ack": {"1"}}.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.srv.URL+path, nil)
		if err != nil {
			return 0, err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, err
		}
		_ = resp.Body.Close()
		return resp.StatusCode, nil
	}
	timedOut := ask()
	n := h.app.projects[timedOut.Project].n
	if code, err := wait(t.Context(), timedOut, "30ms"); err != nil || code != http.StatusNoContent {
		t.Fatalf("timed-out wait: %d %v", code, err)
	}
	late, err := n.SendRequest(node.SendRequest{ChatID: timedOut.Chat, ReplyTo: timedOut.ID, Body: "late", Seat: timedOut.Seat, AuthorKind: node.AuthorAgent})
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := n.UnreadFor("", "claude-ext", "", 10); p.Total != 0 {
		t.Fatalf("a timed-out discuss's late reply was pushed: %+v", p)
	}
	msgs, err := n.ChatMessages(timedOut.Chat, 0, 0, 100)
	if err != nil || !slices.ContainsFunc(msgs, func(m node.ChatMessage) bool { return m.ID == late.ID && !m.Unread }) {
		t.Fatalf("late reply not in history: %+v %v", msgs, err)
	}

	// Cancelled by the caller (no timeout): the reply is delivered.
	cancelled := ask()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); _, _ = wait(ctx, cancelled, "10s") }()
	eventuallyApp(t, "reply waiter subscribed", func() bool {
		h.app.events.mu.Lock()
		defer h.app.events.mu.Unlock()
		return len(h.app.events.subscribers) == 1
	})
	cancel()
	<-done
	reply, err := n.SendRequest(node.SendRequest{ChatID: cancelled.Chat, ReplyTo: cancelled.ID, Body: "on time", Seat: cancelled.Seat, AuthorKind: node.AuthorAgent})
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := n.UnreadFor("", "claude-ext", "", 10); p.Total != 1 || p.Messages[0].ID != reply.ID || p.Messages[0].ForAgent != "a1" {
		t.Fatalf("a cancelled wait's reply not delivered to its subagent: %+v", p)
	}
}

// discussReplyFixture asks the codex seat from an external claude session and
// posts the seat's reply, unread for that session.
func discussReplyFixture(t *testing.T) (*harness, *node.Node, discussResultAPI, node.Message) {
	t.Helper()
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &seatRunner{} })
	dir := t.TempDir()
	code, raw := h.do(t, http.MethodPost, "/discuss", jsonOf(t, map[string]string{
		"folder": dir, "provider": node.ProviderCodex, "source": node.ProviderClaude, "session_id": "claude-ext", "body": "question",
	}), nil)
	var ask discussResultAPI
	if code != http.StatusOK || json.Unmarshal([]byte(raw), &ask) != nil {
		t.Fatalf("discuss: %d %s", code, raw)
	}
	n := h.app.projects[ask.Project].n
	reply, err := n.SendRequest(node.SendRequest{ChatID: ask.Chat, ReplyTo: ask.ID, Body: "42", Seat: ask.Seat, AuthorKind: node.AuthorAgent})
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := n.UnreadFor("", "claude-ext", "", 10); p.Total != 1 || p.Messages[0].ID != reply.ID {
		t.Fatalf("reply not unread for the asking session: %+v", p)
	}
	return h, n, ask, reply
}

// call sends one control API request to srv.
func call(t *testing.T, srv *httptest.Server, method, path, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data)
}

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// The control API routes by project, chat, message and folder (§6.1).
func TestControlAPIRoutes(t *testing.T) {
	p, noDir := newBinding(t, t.TempDir()), newBinding(t, "")
	alice, bob := pairApps(t, p, noDir)
	srv := httptest.NewServer(alice.Handler())
	defer srv.Close()
	alice.mu.Lock()
	legacyN, projN := alice.n, alice.projects[p.ID].n
	alice.mu.Unlock()
	bob.mu.Lock()
	bobProj := bob.projects[p.ID].n
	bob.mu.Unlock()

	legacyChat, err := legacyN.CreateChat([]string{"bob"}, "")
	if err != nil {
		t.Fatal(err)
	}
	projChat, err := projN.NewProjectChat([]string{"bob"})
	if err != nil {
		t.Fatal(err)
	}
	unknown := strings.Repeat("ab", 16)

	// Chat lists: every context without a selector, each naming its project.
	code, body := call(t, srv, http.MethodGet, "/chats", "")
	var all []ChatInfoView
	if err := json.Unmarshal([]byte(body), &all); code != http.StatusOK || err != nil {
		t.Fatalf("GET /chats: %d %s", code, body)
	}
	projects := map[string]string{}
	for _, c := range all {
		projects[c.ID] = c.Project
	}
	if projects[legacyChat.ID] != LegacyProjectID || projects[projChat.ID] != p.ID {
		t.Fatalf("chat projects %v", projects)
	}
	if code, body := call(t, srv, http.MethodGet, "/projects", ""); code != http.StatusOK ||
		!strings.Contains(body, `"id":"`+p.ID+`"`) || !strings.Contains(body, `"id":"`+LegacyProjectID+`"`) {
		t.Fatalf("GET /projects: %d %s", code, body)
	}
	if code, body := call(t, srv, http.MethodGet, "/chats?project="+p.ID, ""); code != http.StatusOK ||
		!strings.Contains(body, projChat.ID) || strings.Contains(body, legacyChat.ID) {
		t.Fatalf("GET /chats?project: %d %s", code, body)
	}
	for path, want := range map[string]int{
		"/chats?project=" + unknown:                          http.StatusNotFound,
		"/chats/" + projChat.ID:                              http.StatusOK,
		"/chats/" + projChat.ID + "/messages":                http.StatusOK,
		"/chats/" + projChat.ID + "?project=legacy":          http.StatusConflict,
		"/chats/" + legacyChat.ID + "?project=" + p.ID:       http.StatusConflict,
		"/chats/" + unknown:                                  http.StatusNotFound,
		"/members?project=" + p.ID:                           http.StatusOK,
		"/inbox":                                             http.StatusOK,
		"/wait?timeout=10ms&chat=" + projChat.ID:             http.StatusNoContent,
		"/wait?timeout=10ms&project=" + noDir.ID:             http.StatusConflict,
		"/unread?project=" + noDir.ID:                        http.StatusConflict,
		"/unread?project=" + p.ID + "&folder=" + t.TempDir(): http.StatusConflict,
		"/unread?folder=" + p.Dir:                            http.StatusOK,
	} {
		if code, body := call(t, srv, http.MethodGet, path, ""); code != want {
			t.Errorf("GET %s: %d %s, want %d", path, code, body, want)
		}
	}

	// Send: chat owner, explicit project, folder, legacy.
	send := func(req map[string]any) (int, node.Message) {
		t.Helper()
		code, body := call(t, srv, http.MethodPost, "/send", jsonOf(t, req))
		var m node.Message
		if code == http.StatusOK {
			if err := json.Unmarshal([]byte(body), &m); err != nil {
				t.Fatal(err)
			}
		}
		return code, m
	}
	if code, m := send(map[string]any{"chat_id": projChat.ID, "body": "hi"}); code != http.StatusOK || m.ChatID != projChat.ID {
		t.Fatalf("send into the project chat: %d %+v", code, m)
	}
	if code, _ := send(map[string]any{"chat_id": projChat.ID, "body": "hi", "project": LegacyProjectID}); code != http.StatusConflict {
		t.Fatalf("send with a foreign project: %d", code)
	}
	if code, _ := send(map[string]any{"to": "bob", "body": "hi", "project": unknown}); code != http.StatusNotFound {
		t.Fatalf("send to an unknown project: %d", code)
	}
	if code, m := send(map[string]any{"to": "bob", "body": "hi", "folder": p.Dir}); code != http.StatusOK || !projN.OwnsChat(m.ChatID) {
		t.Fatalf("send from the project folder: %d %+v", code, m)
	}
	if code, m := send(map[string]any{"to": "bob", "body": "hi", "folder": t.TempDir()}); code != http.StatusOK || !legacyN.OwnsChat(m.ChatID) {
		t.Fatalf("send from another folder: %d %+v", code, m)
	}
	// A reply goes to the context of the message it answers.
	eventuallyLong(t, "bob has the project chat", func() bool { return bobProj.OwnsChat(projChat.ID) })
	fromBob, err := bobProj.SendRequest(node.SendRequest{ChatID: projChat.ID, Body: "from bob"})
	if err != nil {
		t.Fatal(err)
	}
	eventuallyLong(t, "alice got bob's message", func() bool { return projN.OwnsMessage(fromBob.ID) })
	if code, m := send(map[string]any{"reply_to": fromBob.ID, "body": "thanks"}); code != http.StatusOK || m.ChatID != projChat.ID {
		t.Fatalf("reply: %d %+v", code, m)
	}
	// Ack without a chat: each id to its owner; an unknown one is not found.
	code, body = call(t, srv, http.MethodPost, "/ack", jsonOf(t, node.AckRequest{IDs: []string{fromBob.ID, unknown}}))
	var acks []node.AckResult
	if err := json.Unmarshal([]byte(body), &acks); code != http.StatusOK || err != nil || len(acks) != 2 || !acks[0].Found || acks[1].Found {
		t.Fatalf("ack: %d %s", code, body)
	}

	// Sessions: by folder, remembered for the end, listed with their project.
	sess := func(req map[string]any) int {
		t.Helper()
		code, _ := call(t, srv, http.MethodPost, "/sessions", jsonOf(t, req))
		return code
	}
	if code := sess(map[string]any{"session_id": "s1", "provider": "claude", "folder": p.Dir}); code != http.StatusOK {
		t.Fatalf("register in the project folder: %d", code)
	}
	if len(projN.Sessions()) != 1 || len(legacyN.Sessions()) != 0 {
		t.Fatal("session registered in the wrong context")
	}
	if code := sess(map[string]any{"session_id": "s2", "provider": "claude", "folder": p.Dir, "project": noDir.ID}); code != http.StatusConflict {
		t.Fatalf("register in a project without a folder: %d", code)
	}
	if code := sess(map[string]any{"session_id": "s3", "provider": "claude", "folder": t.TempDir(), "project": p.ID}); code != http.StatusConflict {
		t.Fatalf("register outside the project folder: %d", code)
	}
	code, body = call(t, srv, http.MethodGet, "/sessions", "")
	if code != http.StatusOK || !strings.Contains(body, `"project":"`+p.ID+`"`) {
		t.Fatalf("GET /sessions: %d %s", code, body)
	}
	// Claims go to the context of the session's folder, like its unread.
	claim := func(folder string) (int, string) {
		return call(t, srv, http.MethodPost, "/claim", jsonOf(t, node.ClaimRequest{IDs: []string{fromBob.ID}, SessionID: "s1", Folder: folder}))
	}
	if code, body := claim(p.Dir); code != http.StatusOK || strings.TrimSpace(body) != "[]" { // acked above: nothing to claim
		t.Fatalf("claim in the project folder: %d %s", code, body)
	}
	if code, body := claim(""); code != http.StatusOK {
		t.Fatalf("claim without a folder: %d %s", code, body)
	}
	// Reassign goes to the context of the message: a read one is refused, an
	// unread one no session waits for moves only by force (it needs no person).
	reassign := func(id string, force bool) (int, string) {
		return call(t, srv, http.MethodPost, "/reassign", jsonOf(t, node.ReassignRequest{ID: id, SessionID: "s1", Force: force}))
	}
	if code, body := reassign(fromBob.ID, true); code != http.StatusBadRequest || !strings.Contains(body, "not unread") {
		t.Fatalf("reassign a read message: %d %s", code, body)
	}
	again, err := bobProj.SendRequest(node.SendRequest{ChatID: projChat.ID, Body: "from bob again"})
	if err != nil {
		t.Fatal(err)
	}
	eventuallyLong(t, "alice got bob's second message", func() bool { return projN.OwnsMessage(again.ID) })
	if code, body := reassign(again.ID, false); code != http.StatusConflict {
		t.Fatalf("reassign without force: %d %s", code, body)
	}
	if code, body := reassign(again.ID, true); code != http.StatusOK || !strings.Contains(body, `"assigned":"session:s1"`) {
		t.Fatalf("reassign an unread message: %d %s", code, body)
	}
	// The session's in-process module (native): its held unread query, the
	// text of what it delivers and a release go through the control API, and
	// the shell hooks of the same session get nothing from then on.
	if code := sess(map[string]any{"session_id": "s1", "provider": "claude", "folder": p.Dir, "idle": true, "native": true}); code != http.StatusOK {
		t.Fatalf("native registration: %d", code)
	}
	own := url.Values{"folder": {p.Dir}, "session": {"s1"}}
	if code, body := call(t, srv, http.MethodGet, "/unread?"+own.Encode(), ""); code != http.StatusOK || strings.Contains(body, again.ID) {
		t.Fatalf("the shell hooks' unread of a native session: %d %s", code, body)
	}
	own.Set("native", "1")
	own.Set("wait", "1")
	var page node.UnreadPage
	if code, body := call(t, srv, http.MethodGet, "/unread?"+own.Encode(), ""); code != http.StatusOK || json.Unmarshal([]byte(body), &page) != nil ||
		len(page.Messages) != 1 || page.Messages[0].ID != again.ID {
		t.Fatalf("the module's unread: %d %s", code, body)
	}
	var text node.RenderResult
	code, body = call(t, srv, http.MethodPost, "/render", jsonOf(t, node.RenderRequest{Messages: page.Messages, Mode: node.RenderWake, Token: "tok12345", Folder: p.Dir}))
	if code != http.StatusOK || json.Unmarshal([]byte(body), &text) != nil || len(text.Shown) != 1 ||
		!strings.Contains(text.Text, "from bob again") || !strings.Contains(text.Text, node.WakeMarker("tok12345")) {
		t.Fatalf("render: %d %s", code, body)
	}
	if code, body := call(t, srv, http.MethodPost, "/render", `{"mode":"other"}`); code != http.StatusBadRequest {
		t.Fatalf("render with a bad mode: %d %s", code, body)
	}
	grant := func(native bool) string {
		t.Helper()
		code, body := call(t, srv, http.MethodPost, "/claim", jsonOf(t, node.ClaimRequest{IDs: []string{again.ID}, SessionID: "s1", Folder: p.Dir, Native: native, WakeToken: "tok12345"}))
		if code != http.StatusOK {
			t.Fatalf("claim: %d %s", code, body)
		}
		return strings.TrimSpace(body)
	}
	if got := grant(false); got != "[]" {
		t.Fatalf("the shell waiter's claim of a native session: %s", got)
	}
	if got := grant(true); !strings.Contains(got, again.ID) {
		t.Fatalf("the module's claim: %s", got)
	}
	own.Del("wait")
	own.Set("waiter", "1")
	held := func() string {
		t.Helper()
		_, body := call(t, srv, http.MethodGet, "/unread?"+own.Encode(), "")
		return body
	}
	if body := held(); !strings.Contains(body, `"wake_token":"tok12345"`) || !strings.Contains(body, `"total":0`) {
		t.Fatalf("while the wake holds: %s", body)
	}
	if code, body := call(t, srv, http.MethodPost, "/release", jsonOf(t, node.ReleaseRequest{IDs: []string{again.ID}, SessionID: "s1"})); code != http.StatusNoContent {
		t.Fatalf("release: %d %s", code, body)
	}
	if body := held(); strings.Contains(body, "wake_token") || !strings.Contains(body, `"total":1`) {
		t.Fatalf("after the release: %s", body)
	}
	if code, body := call(t, srv, http.MethodPost, "/release", `{"session_id":"s1"}`); code != http.StatusBadRequest {
		t.Fatalf("release without ids: %d %s", code, body)
	}
	if code, _ := call(t, srv, http.MethodDelete, "/sessions/s1", ""); code != http.StatusNoContent {
		t.Fatalf("end session: %d", code)
	}
	if code, _ := call(t, srv, http.MethodDelete, "/sessions/s1", ""); code != http.StatusNotFound {
		t.Fatalf("end an unknown session: %d", code)
	}
	if code, _ := call(t, srv, http.MethodGet, "/chats", ""); code != http.StatusOK {
		t.Fatal("browsers are refused, the CLI is not")
	}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+"/chats", nil)
	req.Header.Set("Origin", srv.URL)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("browser request: %v %v", resp, err)
	} else {
		_ = resp.Body.Close()
	}
}

// Without the legacy network a folder outside every project reaches no
// context.
func TestControlAPINoContext(t *testing.T) {
	p := newBinding(t, t.TempDir())
	a := startApp(t, settings.Settings{Bindings: []settings.ProjectBinding{p}})
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()
	if code, body := call(t, srv, http.MethodPost, "/send", `{"to":"bob","body":"hi","folder":`+jsonOf(t, t.TempDir())+`}`); code != http.StatusBadRequest ||
		!strings.Contains(body, "folder is not in a project") {
		t.Fatalf("send outside every project: %d %s", code, body)
	}
	if code, body := call(t, srv, http.MethodGet, "/unread?folder="+p.Dir, ""); code != http.StatusOK {
		t.Fatalf("unread in the project folder: %d %s", code, body)
	}
	// The caller's folder picks the project; without any folder the only
	// project answers; a folder outside it is refused naming the project.
	sub := filepath.Join(p.Dir, "sub")
	for path, want := range map[string]int{
		"/members?cwd=" + url.QueryEscape(sub):         http.StatusOK,
		"/inbox?cwd=" + url.QueryEscape(p.Dir):         http.StatusOK,
		"/unread?cwd=" + url.QueryEscape(p.Dir):        http.StatusOK,
		"/members":                                     http.StatusOK,
		"/members?cwd=" + url.QueryEscape(t.TempDir()): http.StatusBadRequest,
		"/unread?cwd=" + url.QueryEscape(t.TempDir()):  http.StatusBadRequest,
	} {
		code, body := call(t, srv, http.MethodGet, path, "")
		if code != want || (code == http.StatusBadRequest && !strings.Contains(body, "pass project <id>; known: "+p.ID)) {
			t.Errorf("GET %s: %d %s, want %d", path, code, body, want)
		}
	}
}

// Without the legacy network and with several projects a request that names
// none is refused with the known projects.
func TestControlAPINoContextSeveral(t *testing.T) {
	p, q := newBinding(t, t.TempDir()), newBinding(t, t.TempDir())
	a := startApp(t, settings.Settings{Bindings: []settings.ProjectBinding{p, q}})
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()
	if code, body := call(t, srv, http.MethodGet, "/members", ""); code != http.StatusBadRequest ||
		!strings.Contains(body, p.ID) || !strings.Contains(body, q.ID) {
		t.Fatalf("members naming no project: %d %s", code, body)
	}
	if code, body := call(t, srv, http.MethodGet, "/members?cwd="+url.QueryEscape(q.Dir), ""); code != http.StatusOK {
		t.Fatalf("members in q's folder: %d %s", code, body)
	}
}

func eventuallyLong(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// GET /native is the app's native_claude setting (off by default, overridden
// by the app's environment), and a save of the settings page keeps it.
func TestControlNativeSwitch(t *testing.T) {
	t.Setenv(config.EnvNativeClaude, "")
	native := func(a *App) string {
		t.Helper()
		srv := httptest.NewServer(a.Handler())
		defer srv.Close()
		code, body := call(t, srv, http.MethodGet, "/native", "")
		if code != http.StatusOK {
			t.Fatalf("GET /native: %d %s", code, body)
		}
		return strings.TrimSpace(body)
	}
	if got := native(startApp(t, settings.Settings{})); got != `{"claude":false}` {
		t.Fatalf("default: %s", got)
	}
	a := startApp(t, settings.Settings{NativeClaude: true})
	if got := native(a); got != `{"claude":true}` {
		t.Fatalf("native_claude: true: %s", got)
	}
	// The page's form does not carry the switch.
	form := a.Settings()
	form.NativeClaude = false
	if _, err := a.Apply(t.Context(), form); err != nil {
		t.Fatal(err)
	}
	if got := native(a); got != `{"claude":true}` || !a.Settings().NativeClaude {
		t.Fatalf("after a save of the page: %s", got)
	}
	if a.Settings().NodeConfig("config.json", ":0").NativeClaude != true {
		t.Fatal("the node's config does not carry the switch")
	}
	t.Setenv(config.EnvNativeClaude, "0")
	if got := native(a); got != `{"claude":false}` {
		t.Fatalf("the environment's 0: %s", got)
	}
}

// controlUnread stamps ProjectImplicit true only when the request's folder
// provably resolves via route to the message's project; JSON always keeps Project.
func TestControlUnreadProjectImplicit(t *testing.T) {
	p := newBinding(t, t.TempDir())
	alice, bob := pairAppsWith(t, func(a *App) { a.Launcher = &seatRunner{} }, p)
	srv := httptest.NewServer(alice.Handler())
	defer srv.Close()
	const sid = "claude-implicit"
	if code, body := call(t, srv, http.MethodPost, "/sessions", jsonOf(t, node.SessionRequest{
		SessionID: sid, Provider: node.ProviderClaude, Folder: p.Dir,
	})); code != http.StatusOK {
		t.Fatalf("register: %d %s", code, body)
	}
	discuss := func(req map[string]any) discussResultAPI {
		t.Helper()
		code, body := call(t, srv, http.MethodPost, "/discuss", jsonOf(t, req))
		var r discussResultAPI
		if code != http.StatusOK || json.Unmarshal([]byte(body), &r) != nil {
			t.Fatalf("discuss %v: %d %s", req, code, body)
		}
		return r
	}
	localAsk := discuss(map[string]any{
		"folder": p.Dir, "provider": node.ProviderCodex, "source": node.ProviderClaude,
		"session_id": sid, "body": "shared local q", "shared": true,
	})
	topicAsk := discuss(map[string]any{
		"folder": p.Dir, "provider": node.ProviderCodex, "source": node.ProviderClaude,
		"session_id": sid, "body": "topic q", "topic": "notes",
	})
	localReply, err := alice.projects[localAsk.Project].n.SendRequest(node.SendRequest{
		ChatID: localAsk.Chat, ReplyTo: localAsk.ID, Body: "local ans", Seat: localAsk.Seat, AuthorKind: node.AuthorAgent,
	})
	if err != nil {
		t.Fatal(err)
	}
	topicReply, err := alice.projects[topicAsk.Project].n.SendRequest(node.SendRequest{
		ChatID: topicAsk.Chat, ReplyTo: topicAsk.ID, Body: "topic ans", Seat: topicAsk.Seat, AuthorKind: node.AuthorAgent,
	})
	if err != nil {
		t.Fatal(err)
	}
	netChat, err := bob.projects[p.ID].n.NewProjectChat([]string{"alice"})
	if err != nil {
		t.Fatal(err)
	}
	netMsg, err := bob.projects[p.ID].n.SendRequest(node.SendRequest{
		ChatID: netChat.ID, Body: "network q", Ask: []string{"alice"}, AuthorKind: node.AuthorHuman,
	})
	if err != nil {
		t.Fatal(err)
	}
	fetch := func(q url.Values) map[string]node.UnreadMessage {
		t.Helper()
		code, body := call(t, srv, http.MethodGet, "/unread?"+q.Encode(), "")
		var page node.UnreadPage
		if code != http.StatusOK || json.Unmarshal([]byte(body), &page) != nil {
			t.Fatalf("unread %v: %d %s", q, code, body)
		}
		out := map[string]node.UnreadMessage{}
		for _, m := range page.Messages {
			out[m.ID] = m
		}
		return out
	}
	eventuallyLong(t, "network msg at alice", func() bool {
		_, ok := fetch(url.Values{"folder": {p.Dir}, "session": {sid}})[netMsg.ID]
		return ok
	})
	got := fetch(url.Values{"folder": {p.Dir}, "session": {sid}})
	if m, ok := got[netMsg.ID]; !ok || m.Project != p.ID || !m.ProjectImplicit {
		t.Fatalf("exact folder network msg: %+v", m)
	}
	if m, ok := got[localReply.ID]; !ok || m.Project != localAsk.Project || m.ProjectImplicit {
		t.Fatalf("dual-folder local msg should not be implicit: %+v", m)
	}
	if m, ok := got[topicReply.ID]; !ok || m.Project != topicAsk.Project || m.ProjectImplicit {
		t.Fatalf("topic chat msg should not be implicit: %+v", m)
	}

	// Single local-only folder via joined=1: implicit when folder matches, false when folder omitted.
	soloDir := t.TempDir()
	solo := newBinding(t, soloDir)
	solo.Scope = settings.ProjectScopeLocal
	soloApp := startApp(t, settings.Settings{Bindings: []settings.ProjectBinding{solo}})
	soloSrv := httptest.NewServer(soloApp.Handler())
	defer soloSrv.Close()
	soloN := soloApp.projects[solo.ID].n
	seat, err := soloN.JoinSeat(node.ProviderClaude, "s-join")
	if err != nil {
		t.Fatal(err)
	}
	chat, err := soloN.NewProjectChat(nil)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := soloN.SendRequest(node.SendRequest{
		ChatID: chat.ID, Body: "ping", AskSeats: []string{seat.ID}, AuthorKind: node.AuthorHuman,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		q        url.Values
		implicit bool
	}{
		{"matching folder", url.Values{"joined": {"1"}, "folder": {soloDir}, "session": {"s-join"}}, true},
		{"no folder", url.Values{"joined": {"1"}, "session": {"s-join"}}, false},
	} {
		code, body := call(t, soloSrv, http.MethodGet, "/unread?"+tc.q.Encode(), "")
		var page node.UnreadPage
		if code != http.StatusOK || json.Unmarshal([]byte(body), &page) != nil || len(page.Messages) != 1 {
			t.Fatalf("%s: %d %s", tc.name, code, body)
		}
		m := page.Messages[0]
		if m.ID != msg.ID || m.Project != solo.ID || m.ProjectImplicit != tc.implicit {
			t.Fatalf("%s: got %+v, want project=%s implicit=%v", tc.name, m, solo.ID, tc.implicit)
		}
	}
}

// GET /chats?compact=1 returns compact paginated summaries well under MCP
// output limits, cursor walks all chats without duplicates or gaps, full
// preserves LastMessage, and bare GET /chats keeps returning the legacy array.
func TestControlChatsCompactAndPagination(t *testing.T) {
	dir1, dir2 := t.TempDir(), t.TempDir()
	p1, p2 := newBinding(t, dir1), newBinding(t, dir2)
	p1.Alias, p2.Alias = "alpha", "beta"
	a := startApp(t, settings.Settings{
		Code:     "K7Q2-MXPA-4RTB",
		Peers:    []config.Peer{{Name: "bob", Addr: "127.0.0.1:1"}},
		Bindings: []settings.ProjectBinding{p1, p2},
	})
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()

	bigBody := strings.Repeat("detailed-message-payload-", 80) // ~2 KB per chat
	const legacyCount = 68
	for i := range legacyCount {
		ci, err := a.n.CreateChat([]string{"bob"}, "area"+string(rune('a'+i/26))+string(rune('a'+i%26)))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.n.SendChat(node.ChatSend{ChatID: ci.ID, Body: bigBody}); err != nil {
			t.Fatal(err)
		}
	}
	for _, pid := range []string{p1.ID, p2.ID} {
		proj := a.projects[pid].n
		ci, err := proj.NewProjectChat(nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := proj.SendChat(node.ChatSend{ChatID: ci.ID, Body: bigBody}); err != nil {
			t.Fatal(err)
		}
	}
	const wantTotal = legacyCount + 2

	// Bare GET /chats preserves the legacy array with full LastMessage.
	code, legacyBody := call(t, srv, http.MethodGet, "/chats", "")
	var legacyList []ChatInfoView
	if code != http.StatusOK || json.Unmarshal([]byte(legacyBody), &legacyList) != nil || len(legacyList) != wantTotal {
		t.Fatalf("bare GET /chats: %d len=%d", code, len(legacyList))
	}

	// Default compact=1 page (limit 20) is far smaller than legacy full dump.
	code, compactBody := call(t, srv, http.MethodGet, "/chats?compact=1", "")
	var first node.ChatPage[node.CompactChat]
	if code != http.StatusOK || json.Unmarshal([]byte(compactBody), &first) != nil {
		t.Fatalf("compact GET /chats: %d %s", code, compactBody)
	}
	if first.Total != wantTotal || len(first.Chats) != node.DefaultChatPageLimit || first.Next == "" {
		t.Fatalf("compact page 1: total=%d len=%d next=%q", first.Total, len(first.Chats), first.Next)
	}
	if strings.Contains(compactBody, `"last_message"`) || strings.Contains(compactBody, `"members"`) {
		t.Fatalf("compact leaked full fields: %s", compactBody[:min(400, len(compactBody))])
	}
	if len(compactBody) >= 16000 || len(compactBody)*10 >= len(legacyBody) {
		t.Fatalf("compact not small enough: compact=%d legacy=%d", len(compactBody), len(legacyBody))
	}
	t.Logf("70 chats: compact(limit=20)=%d chars (~%d tok), legacy(full 70)=%d chars (~%d tok)",
		len(compactBody), (len(compactBody)+3)/4, len(legacyBody), (len(legacyBody)+3)/4)

	// Paginate all 70 chats via limit=15 + cursor: no duplicates, no gaps, sorted LastAt desc, ID asc.
	seen := map[string]bool{}
	var all []node.CompactChat
	cursor := ""
	for pages := 0; ; pages++ {
		if pages > 10 {
			t.Fatalf("pagination did not terminate after %d pages", pages)
		}
		q := url.Values{"compact": {"1"}, "limit": {"15"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		code, body := call(t, srv, http.MethodGet, "/chats?"+q.Encode(), "")
		var page node.ChatPage[node.CompactChat]
		if code != http.StatusOK || json.Unmarshal([]byte(body), &page) != nil {
			t.Fatalf("page %d: %d %s", pages, code, body)
		}
		if page.Total != wantTotal {
			t.Fatalf("page %d total=%d, want %d", pages, page.Total, wantTotal)
		}
		for _, c := range page.Chats {
			if seen[c.ID] {
				t.Fatalf("duplicate chat %s on page %d", c.ID, pages)
			}
			seen[c.ID] = true
			all = append(all, c)
		}
		if page.Next == "" {
			break
		}
		cursor = page.Next
	}
	if len(all) != wantTotal {
		t.Fatalf("paginated count %d, want %d", len(all), wantTotal)
	}
	for i := 1; i < len(all); i++ {
		prev, cur := all[i-1], all[i]
		if cur.LastAt.After(prev.LastAt) || (cur.LastAt.Equal(prev.LastAt) && cur.ID < prev.ID) {
			t.Fatalf("out of order at %d: %v/%s before %v/%s", i, prev.LastAt, prev.ID, cur.LastAt, cur.ID)
		}
	}

	// project selector with compact=1 populates project_name and folder.
	code, body := call(t, srv, http.MethodGet, "/chats?compact=1&project="+p1.ID, "")
	var p1Page node.ChatPage[node.CompactChat]
	if code != http.StatusOK || json.Unmarshal([]byte(body), &p1Page) != nil || len(p1Page.Chats) != 1 {
		t.Fatalf("project compact: %d %s", code, body)
	}
	if got := p1Page.Chats[0]; got.Project != p1.ID || got.ProjectName != "alpha" || got.Folder != dir1 {
		t.Fatalf("project compact metadata: %+v", got)
	}

	// Paginated full (limit without compact=1) preserves LastMessage.
	code, body = call(t, srv, http.MethodGet, "/chats?limit=3", "")
	var fullPage node.ChatPage[ChatInfoView]
	if code != http.StatusOK || json.Unmarshal([]byte(body), &fullPage) != nil || len(fullPage.Chats) != 3 || fullPage.Total != wantTotal || fullPage.Next == "" {
		t.Fatalf("full paginated: %d len=%d total=%d next=%q", code, len(fullPage.Chats), fullPage.Total, fullPage.Next)
	}
	if fullPage.Chats[0].LastMessage == nil || fullPage.Chats[0].LastMessage.Body != bigBody {
		t.Fatalf("full paginated dropped LastMessage: %+v", fullPage.Chats[0].LastMessage)
	}

	// Invalid limit and cursor return 400.
	for _, bad := range []string{"/chats?limit=0", "/chats?limit=-1", "/chats?limit=abc", "/chats?cursor=bad"} {
		if code, _ := call(t, srv, http.MethodGet, bad, ""); code != http.StatusBadRequest {
			t.Errorf("GET %s: %d, want 400", bad, code)
		}
	}
}

// GET /seats prefers the local project over a network project in the same
// folder, and outside any project returns a bounded nearest-folder-first list
// with client-neutral wording (no --project).
func TestControlSeatsPrefersLocalAndNoContext(t *testing.T) {
	root := t.TempDir()
	mkdir := func(elems ...string) string {
		p := filepath.Join(elems...)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	sharedDir := mkdir(root, "work", "app")
	netOnlyDir := mkdir(root, "work", "netonly")

	netProj := newBinding(t, sharedDir)
	netProj.Alias = "app-net"
	localProj := newBinding(t, sharedDir)
	localProj.Scope = settings.ProjectScopeLocal
	localProj.Alias = "app-local"
	netOnly := newBinding(t, netOnlyDir)
	netOnly.Alias = "net-only"

	// Add 10 more projects (some near root/work/near, some elsewhere, one with empty Dir)
	// plus an ephemeral local chat binding (c.chat != nil) that must be excluded.
	bindings := []settings.ProjectBinding{netProj, localProj, netOnly}
	nearDir := mkdir(root, "work", "near", "sib")
	nearProj := newBinding(t, nearDir)
	nearProj.Alias = "nearest"
	bindings = append(bindings, nearProj)
	noDirProj := newBinding(t, "")
	noDirProj.Alias = "nodir"
	bindings = append(bindings, noDirProj)
	for i := range 8 {
		b := newBinding(t, mkdir(root, "far", "p"+string(rune('a'+i))))
		b.Alias = "far-" + string(rune('a'+i))
		bindings = append(bindings, b)
	}
	eph := newBinding(t, "")
	eph.Scope = settings.ProjectScopeLocal
	eph.Alias = "ephemeral-chat"
	eph.Chat = &settings.LocalChat{Temporary: true, Folder: sharedDir}
	bindings = append(bindings, eph)

	a := startApp(t, settings.Settings{Bindings: bindings})
	srv := httptest.NewServer(a.Handler())
	defer srv.Close()

	// Add a seat to the local project in sharedDir.
	if _, err := a.projects[localProj.ID].n.AddSeat(node.SeatRequest{Provider: node.ProviderCodex, Label: "Codex", Defer: true}); err != nil {
		t.Fatal(err)
	}

	// Folder with BOTH network + local project returns the local project's seats.
	code, body := call(t, srv, http.MethodGet, "/seats?cwd="+url.QueryEscape(sharedDir), "")
	var seats []node.SeatView
	if code != http.StatusOK || json.Unmarshal([]byte(body), &seats) != nil || len(seats) != 1 || seats[0].Label != "Codex" {
		t.Fatalf("seats in dual folder: %d %s", code, body)
	}
	// Explicit network project still forwards to the network project ([]).
	code, body = call(t, srv, http.MethodGet, "/seats?project="+netProj.ID, "")
	if code != http.StatusOK || strings.TrimSpace(body) != "[]" {
		t.Fatalf("seats with explicit network project: %d %s", code, body)
	}
	// Folder with only a network project falls back to it ([]).
	code, body = call(t, srv, http.MethodGet, "/seats?cwd="+url.QueryEscape(netOnlyDir), "")
	if code != http.StatusOK || strings.TrimSpace(body) != "[]" {
		t.Fatalf("seats in network-only folder: %d %s", code, body)
	}

	// Outside any project: bounded to 8, nearest folder first, excludes ephemeral, client-neutral (no --project).
	outside := filepath.Join(root, "work", "near", "me")
	code, body = call(t, srv, http.MethodGet, "/seats?cwd="+url.QueryEscape(outside), "")
	if code != http.StatusBadRequest {
		t.Fatalf("seats outside project: %d %s", code, body)
	}
	if strings.Contains(body, "--project") {
		t.Fatalf("error still contains --project: %s", body)
	}
	if !strings.HasPrefix(body, "folder is not in a project: pass project <id>; known: ") {
		t.Fatalf("unexpected error prefix: %s", body)
	}
	if strings.Contains(body, "ephemeral-chat") || strings.Contains(body, eph.ID) {
		t.Fatalf("ephemeral chat leaked into known projects: %s", body)
	}
	// Nearest folder (root/work/near/sib) must come first.
	wantFirst := "known: nearest (" + nearProj.ID + ", " + nearDir + ")"
	if !strings.Contains(body, wantFirst) {
		t.Fatalf("nearest project not first: %s (want %q)", body, wantFirst)
	}
	// 13 non-ephemeral projects -> 8 shown + "; +5 more (use projects)".
	if !strings.Contains(body, "; +5 more (use projects)") {
		t.Fatalf("missing bounded overflow suffix: %s", body)
	}
	// Verify empty dir is omitted (no trailing comma) when noDirProj is included (query from unrelated dir with few bindings).
	a2 := startApp(t, settings.Settings{Bindings: []settings.ProjectBinding{noDirProj, nearProj}})
	srv2 := httptest.NewServer(a2.Handler())
	defer srv2.Close()
	code, body = call(t, srv2, http.MethodGet, "/seats?cwd="+url.QueryEscape(t.TempDir()), "")
	if code != http.StatusBadRequest || !strings.Contains(body, "nodir ("+noDirProj.ID+")") {
		t.Fatalf("empty dir formatting: %d %s", code, body)
	}
}
