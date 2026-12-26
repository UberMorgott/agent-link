package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/UberMorgott/agent-link/internal/node"
)

// seatRunner is a DirectLauncher whose turns succeed at once, naming a new
// session "<provider>-1" and keeping a resumed one.
type seatRunner struct {
	mu    sync.Mutex
	specs []node.LaunchSpec
}

func (*seatRunner) Launch(context.Context, node.LaunchSpec) error { return nil }
func (*seatRunner) Direct(string) bool                            { return true }
func (r *seatRunner) Run(_ context.Context, spec node.LaunchSpec, started func(string)) error {
	r.mu.Lock()
	r.specs = append(r.specs, spec)
	r.mu.Unlock()
	started(cmpOr(spec.ResumeID, spec.Provider+"-1"))
	return nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// The seats API: add Claude and Codex to a project, ask Codex from the
// composer, stop, start and remove; errors are coded.
func TestProjectSeatsAPI(t *testing.T) {
	runner := &seatRunner{}
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = runner })
	site := localProjectForTest(t, h, "Сайт", t.TempDir())
	base := "projects/" + site.ID + "/seats"
	var claude, codex node.SeatView
	if code, raw := h.api(t, http.MethodPost, base, map[string]any{"provider": "claude"}, &claude); code != http.StatusOK || claude.Label != "Claude" {
		t.Fatalf("add claude: %d %s", code, raw)
	}
	if code, raw := h.api(t, http.MethodPost, base, map[string]any{"provider": "codex"}, &codex); code != http.StatusOK || codex.Label != "Codex" {
		t.Fatalf("add codex: %d %s", code, raw)
	}
	var gemini node.SeatView
	if code, raw := h.api(t, http.MethodPost, base, map[string]any{"provider": "agy"}, &gemini); code != http.StatusOK || gemini.Label != "Gemini" || gemini.Provider != node.ProviderAgy {
		t.Fatalf("add gemini: %d %s", code, raw)
	}
	if code, raw := h.api(t, http.MethodPost, base+"/"+gemini.ID+"/remove", nil, nil); code != http.StatusOK {
		t.Fatalf("remove gemini: %d %s", code, raw)
	}
	h.wantError(t, http.MethodPost, base, map[string]any{"provider": "gpt"}, http.StatusBadRequest, "bad_request")
	h.wantError(t, http.MethodPost, base+"/seat-none/stop", nil, http.StatusNotFound, "not_found")
	var seats []node.SeatView
	deadline := time.Now().Add(10 * time.Second)
	for {
		h.api(t, http.MethodGet, base, nil, &seats)
		if len(seats) == 2 && seats[0].SessionID == "claude-1" && seats[1].SessionID == "codex-1" && seats[1].Status == node.SeatOffline {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("seats %+v", seats)
		}
		time.Sleep(20 * time.Millisecond)
	}
	var chat ChatInfoView
	if code, raw := h.api(t, http.MethodPost, "projects/"+site.ID+"/chats", map[string]any{"participants": []string{}}, &chat); code != http.StatusOK {
		t.Fatalf("chat: %d %s", code, raw)
	}
	var m node.Message
	if code, raw := h.api(t, http.MethodPost, "projects/"+site.ID+"/send", map[string]any{"chat_id": chat.ID, "body": "hi", "ask_seats": []string{codex.ID}}, &m); code != http.StatusOK ||
		len(m.AskSeats) != 1 || m.AskSeats[0] != codex.ID {
		t.Fatalf("send: %d %s", code, raw)
	}
	var v node.SeatView
	if code, raw := h.api(t, http.MethodPost, base+"/"+codex.ID+"/stop", nil, &v); code != http.StatusOK || v.Status != node.SeatStopped {
		t.Fatalf("stop: %d %s", code, raw)
	}
	if code, raw := h.api(t, http.MethodPost, base+"/"+codex.ID+"/start", map[string]any{}, &v); code != http.StatusOK || v.Status == node.SeatStopped {
		t.Fatalf("start: %d %s", code, raw)
	}
	if code, raw := h.api(t, http.MethodPost, base+"/"+claude.ID+"/remove", nil, &seats); code != http.StatusOK || len(seats) != 1 || strings.Contains(raw, claude.ID) {
		t.Fatalf("remove: %d %s", code, raw)
	}
}

// A network project takes no new seats (its agents are the sessions opened
// in its folder): adding or starting one names why, stop and remove pass.
func TestNetworkProjectSeatsRefused(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &seatRunner{} })
	var site ProjectView
	if code, raw := h.api(t, http.MethodPost, "projects", map[string]any{"name": "Сайт", "dir": t.TempDir()}, &site); code != http.StatusOK {
		t.Fatalf("create: %d %s", code, raw)
	}
	base := "projects/" + site.ID + "/seats"
	h.wantError(t, http.MethodPost, base, map[string]any{"provider": "claude"}, http.StatusConflict, "seats_local_only")
	h.wantError(t, http.MethodPost, base, map[string]any{"provider": "agy"}, http.StatusConflict, "seats_local_only")
	h.wantError(t, http.MethodPost, base+"/seat-none/start", map[string]any{}, http.StatusConflict, "seats_local_only")
	h.wantError(t, http.MethodPost, base+"/seat-none/stop", nil, http.StatusNotFound, "not_found")
	if code, raw := h.api(t, http.MethodGet, base, nil, nil); code != http.StatusOK {
		t.Fatalf("list: %d %s", code, raw)
	}
	// The node's own refusal (node.ErrSeatsDisabled) names the same reason,
	// not a bad request.
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/ui/api/"+base, nil)
	r.SetPathValue("pid", site.ID)
	w := httptest.NewRecorder()
	h.app.projectSeats(true, func(*node.Node, *http.Request) (any, error) { return nil, node.ErrSeatsDisabled })(w, r)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"seats_local_only"`) {
		t.Fatalf("node refusal: %d %s", w.Code, w.Body.String())
	}
}
