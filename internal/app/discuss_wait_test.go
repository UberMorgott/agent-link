package app

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// A waits for B from the moment its question is posted, not from its first
// request for the answer: B never asks A back meanwhile. The wait ends with the
// call: an answer that timed out, a caller that went away, one that never waits.
func TestDiscussWaitsFromTheQuestion(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &seatRunner{} })
	dir := repoDir(t)
	a := joinAs(t, h, map[string]any{"session_id": "s-1", "source": "claude", "folder": dir})
	joinAs(t, h, map[string]any{"session_id": "t-1", "source": "codex", "folder": dir})
	ask := func(from, source, with, wait string) discussResultAPI {
		t.Helper()
		body := map[string]any{"folder": dir, "session_id": from, "source": source, "provider": with, "body": "q", "shared": true}
		if wait != "" {
			body["wait"] = wait
		}
		code, raw := h.do(t, http.MethodPost, "/discuss", jsonOf(t, body), nil)
		var got discussResultAPI
		if err := json.Unmarshal([]byte(raw), &got); code != http.StatusOK || err != nil {
			t.Fatalf("discuss: %d %s", code, raw)
		}
		return got
	}
	back := func(what string, want bool) {
		t.Helper()
		if got := ask("t-1", "codex", "claude", ""); (got.Seat == a.Seat) != want {
			t.Fatalf("%s: B's question went to %s, A is %s", what, got.Seat, a.Seat)
		}
	}
	ask("s-1", "claude", "codex", "")
	back("A posted without waiting", true)
	q := ask("s-1", "claude", "codex", "5m")
	back("A waits, before its first request", false)
	ctx, cancel := context.WithCancel(t.Context())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, h.srv.URL+discussReplyPath(q, "1m"), nil)
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
	time.Sleep(100 * time.Millisecond)
	back("A waits", false)
	cancel()
	<-gone
	eventuallyApp(t, "A's wait to end with its caller", func() bool { return ask("t-1", "codex", "claude", "").Seat == a.Seat })
	q = ask("s-1", "claude", "codex", "30ms")
	if code, raw := h.do(t, http.MethodGet, discussReplyPath(q, "30ms"), "", nil); code != http.StatusNoContent {
		t.Fatalf("wait: %d %s", code, raw)
	}
	back("A's wait timed out", true)
	// A caller that waits in several requests waits between them too.
	q = ask("s-1", "claude", "codex", "5m")
	if code, raw := h.do(t, http.MethodGet, discussReplyPath(q, "30ms"), "", nil); code != http.StatusNoContent {
		t.Fatalf("wait: %d %s", code, raw)
	}
	back("A is between two requests", false)
}

// A session that waits is asked by nobody else either: not in the chain of a
// person's message, not by the person, not in another chat it joined.
func TestWaitingSessionIsNotAskedInAnyChain(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &seatRunner{} })
	dir := repoDir(t)
	me, other := map[string]any{"session_id": "s-1", "source": "claude", "folder": dir}, map[string]any{"session_id": "t-1", "source": "codex", "folder": dir}
	a, b := joinAs(t, h, me), joinAs(t, h, other)
	me["topic"], other["topic"] = "plan", "plan"
	inTopic := joinAs(t, h, me)
	joinAs(t, h, other)
	ask := func(body map[string]any) discussResultAPI {
		t.Helper()
		body["folder"], body["body"], body["shared"] = dir, "q", true
		code, raw := h.do(t, http.MethodPost, "/discuss", jsonOf(t, body), nil)
		var got discussResultAPI
		if err := json.Unmarshal([]byte(raw), &got); code != http.StatusOK || err != nil {
			t.Fatalf("discuss: %d %s", code, raw)
		}
		return got
	}
	q := ask(map[string]any{"session_id": "s-1", "source": "claude", "provider": "codex", "wait": "5m"})
	if q.Seat != b.Seat {
		t.Fatalf("A asked %s, B is %s", q.Seat, b.Seat)
	}
	if code, raw := h.api(t, http.MethodPost, "projects/"+a.Project+"/send", map[string]any{"chat_id": a.Chat, "body": "hi", "ask_seats": []string{b.Seat}}, nil); code != http.StatusOK {
		t.Fatalf("send: %d %s", code, raw)
	}
	for what, body := range map[string]map[string]any{
		"B after a person's message": {"session_id": "t-1", "source": "codex", "provider": "claude"},
		"the person":                 {"provider": "claude"},
		"B in another chat":          {"session_id": "t-1", "source": "codex", "provider": "claude", "topic": "plan"},
	} {
		if got := ask(body); got.Seat == a.Seat || got.Seat == inTopic.Seat {
			t.Errorf("%s asks the waiting session", what)
		}
	}
}
