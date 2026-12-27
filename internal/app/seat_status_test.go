package app

import (
	"net/http"
	"slices"
	"testing"

	"github.com/UberMorgott/agent-link/internal/node"
)

// POST .../seats/{sid}/start releases paused asks (ResumeSeat), while discuss's
// automatic StartSeat does not.
func TestOwnerStartReleasesPausedButDiscussStartDoesNot(t *testing.T) {
	h := projectsHarness(t, "alice", "", func(a *App) { a.Launcher = &seatRunner{} })
	dir := repoDir(t)
	joined := joinAs(t, h, map[string]any{"session_id": "s-1", "source": "claude", "folder": dir})
	base := "projects/" + joined.Project + "/seats"
	var codex node.SeatView
	if code, raw := h.api(t, http.MethodPost, base, map[string]any{"provider": "codex"}, &codex); code != http.StatusOK {
		t.Fatalf("add codex: %d %s", code, raw)
	}
	n := h.app.projects[joined.Project].n
	eventuallyApp(t, "codex intro done", func() bool {
		for _, s := range n.Seats() {
			if s.ID == codex.ID {
				return s.SessionID != "" && s.Status == node.SeatOffline
			}
		}
		return false
	})
	n.SetAutonomy(node.Autonomy{MaxDepth: 1})
	// Build a hop-limited ask on codex (depth 2 > MaxDepth 1): human -> claude -> codex.
	m0, err := n.SendRequest(node.SendRequest{ChatID: joined.Chat, Body: "start", AuthorKind: node.AuthorHuman, AskSeats: []string{joined.Seat}})
	if err != nil {
		t.Fatal(err)
	}
	m1, err := n.SendRequest(node.SendRequest{ChatID: joined.Chat, Body: "hop1", ReplyTo: m0.ID, SessionID: "s-1", AuthorKind: node.AuthorAgent, AskSeats: []string{codex.ID}})
	if err != nil {
		t.Fatal(err)
	}
	m2, err := n.SendRequest(node.SendRequest{ChatID: joined.Chat, Body: "hop2", ReplyTo: m1.ID, Seat: codex.ID, AuthorKind: node.AuthorAgent, AskSeats: []string{joined.Seat}})
	if err != nil {
		t.Fatal(err)
	}
	pausedAsk, err := n.SendRequest(node.SendRequest{ChatID: joined.Chat, Body: "past limit", ReplyTo: m2.ID, SessionID: "s-1", AuthorKind: node.AuthorAgent, AskSeats: []string{codex.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if pausedAsk.HoldReason != node.HoldAutoLimit {
		t.Fatalf("expected auto_limit hold, got %+v", pausedAsk)
	}
	// Clear earlier asks on codex so only the paused ask remains pending.
	if _, err := n.Ack(joined.Chat, node.AckRequest{IDs: []string{m1.ID}}); err != nil {
		t.Fatal(err)
	}
	// Wait until codex has handled m1 (or only pausedAsk is pending).
	eventuallyApp(t, "codex paused on hop-limit ask", func() bool {
		for _, s := range n.Seats() {
			if s.ID == codex.ID {
				return s.Status == node.SeatPaused && len(s.Pending) == 1 && s.Pending[0].ID == pausedAsk.ID && !s.Pending[0].Released
			}
		}
		return false
	})

	// Automatic StartSeat (as discuss/invite call it) must NOT release pausedAsk.
	if _, err := n.StartSeat(codex.ID, false); err != nil {
		t.Fatal(err)
	}
	// Also verify POST /discuss (shared, adding a new gemini seat -> StartSeat) leaves codex paused.
	if code, raw := h.do(t, http.MethodPost, "/discuss", jsonOf(t, map[string]any{
		"folder": dir, "provider": "agy", "body": "side question", "session_id": "s-1", "source": "claude", "shared": true,
	}), nil); code != http.StatusOK {
		t.Fatalf("shared discuss: %d %s", code, raw)
	}
	codexView := func() node.SeatView {
		for _, s := range n.Seats() {
			if s.ID == codex.ID {
				return s
			}
		}
		return node.SeatView{}
	}
	if s := codexView(); s.Status != node.SeatPaused || !slices.ContainsFunc(s.Pending, func(p node.SeatPending) bool { return p.ID == pausedAsk.ID && !p.Released }) {
		t.Fatalf("automatic StartSeat/discuss released paused ask: %+v", s)
	}

	// Explicit owner POST .../seats/{sid}/start (ResumeSeat) MUST release pausedAsk.
	var started node.SeatView
	if code, raw := h.api(t, http.MethodPost, base+"/"+codex.ID+"/start", map[string]any{}, &started); code != http.StatusOK {
		t.Fatalf("owner start: %d %s", code, raw)
	}
	if started.Status == node.SeatPaused || !slices.ContainsFunc(started.Pending, func(p node.SeatPending) bool { return p.ID == pausedAsk.ID && p.Released }) {
		t.Fatalf("owner start did not release paused ask: %+v", started)
	}
	// Verify pausedAsk is now actually runnable (not stuck paused).
	eventuallyApp(t, "released ask handled", func() bool {
		return !slices.ContainsFunc(codexView().Pending, func(p node.SeatPending) bool { return p.ID == pausedAsk.ID })
	})
}
