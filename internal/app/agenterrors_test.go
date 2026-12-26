package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/UberMorgott/agent-link/internal/node"
)

// The calls only an agent makes refuse in English, also with a code the UI's
// calls answer; those keep Russian for the person.
func TestAgentErrorsEnglish(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &seatRunner{} })
	for _, c := range []struct{ path, body, code string }{
		{"/discuss", "{", "bad_request"},
		{"/discuss", `{"provider":"codex"}`, "bad_request"},
		{"/discuss", jsonOf(t, map[string]any{"folder": t.TempDir() + "/none", "provider": "codex", "body": "x"}), "dir"},
		{"/discuss", jsonOf(t, map[string]any{"folder": t.TempDir(), "provider": "codex", "body": "x", "chat": "none"}), "not_found"},
		{"/discuss/finish", "{", "bad_request"},
		{"/discuss/finish", `{}`, "bad_request"},
		{"/discuss/finish", `{"chat":"none"}`, "not_found"},
		{"/join", "{", "bad_request"},
		{"/join", `{"session_id":"s","source":"other"}`, "bad_request"},
		{"/invite", "{", "bad_request"},
		{"/invite", `{"session_id":"s","source":"claude","with":["codex"]}`, "empty_body"},
	} {
		if status, raw := h.do(t, http.MethodPost, c.path, c.body, nil); status < 400 || !strings.Contains(raw, `"code":"`+c.code+`"`) || cyrillic.MatchString(raw) {
			t.Errorf("%s %s: %d %s", c.path, c.body, status, raw)
		}
	}
	if status, raw := h.api(t, http.MethodPost, "projects/join", "not an object", nil); status != http.StatusBadRequest || !strings.Contains(raw, uiStrings["error.bad_request"][:20]) {
		t.Errorf("the UI's call: %d %s", status, raw)
	}
	for key, text := range agentErrors {
		if text == "" || cyrillic.MatchString(text) {
			t.Errorf("%s: %q", key, text)
		}
	}
	if got := agentText("join_unknown", "{project}", "p"); !strings.Contains(got, "«p»") {
		t.Errorf("vars: %q", got)
	}
	if got := agentText("nickname"); cyrillic.MatchString(got) || !strings.Contains(got, "nickname") {
		t.Errorf("a code without an agent's text: %q", got)
	}
}

// A held question promises a retry only when there is one.
func TestDiscussHeldRetry(t *testing.T) {
	held := func(st node.SeatAskState) string {
		w := httptest.NewRecorder()
		writeDiscussHeld(w, st, "")
		return w.Body.String()
	}
	if got := held(node.SeatAskState{Error: "exit status 1", RetryAt: time.Now()}); !strings.Contains(got, "; next try ") || !strings.Contains(got, "waits for it or a person") {
		t.Errorf("with a retry: %s", got)
	}
	if got := held(node.SeatAskState{Error: "exit status 1"}); strings.Contains(got, "next try") || !strings.Contains(got, "no automatic retry left: the question waits for a person") {
		t.Errorf("without a retry: %s", got)
	}
}
