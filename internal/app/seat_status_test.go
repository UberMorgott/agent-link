package app

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/UberMorgott/agent-link/internal/node"
)

// blockingSeatRunner holds every turn open until gate is closed or ctx ends.
type blockingSeatRunner struct {
	mu      sync.Mutex
	started int
	gate    chan struct{}
}

func (*blockingSeatRunner) Launch(context.Context, node.LaunchSpec) error { return nil }
func (*blockingSeatRunner) Direct(string) bool                            { return true }
func (r *blockingSeatRunner) Run(ctx context.Context, spec node.LaunchSpec, started func(string)) error {
	r.mu.Lock()
	r.started++
	r.mu.Unlock()
	started(cmpOr(spec.ResumeID, spec.Provider+"-1"))
	select {
	case <-r.gate:
	case <-ctx.Done():
		return ctx.Err()
	}
	return nil
}

// POST /join propagates turn_queued from a seat waiting for a TurnGate slot.
func TestJoinPropagatesTurnQueued(t *testing.T) {
	runner := &blockingSeatRunner{gate: make(chan struct{})}
	h := projectsHarness(t, "alice", "", func(a *App) {
		a.Launcher = runner
		a.turns = node.NewTurnGate(1)
	})
	t.Cleanup(func() { close(runner.gate) })
	dir := repoDir(t)
	first := joinAs(t, h, map[string]any{"session_id": "s-1", "source": "claude", "folder": dir})
	base := "projects/" + first.Project + "/seats"
	var claude, codex node.SeatView
	if code, raw := h.api(t, http.MethodPost, base, map[string]any{"provider": "claude"}, &claude); code != http.StatusOK {
		t.Fatalf("add claude: %d %s", code, raw)
	}
	eventuallyApp(t, "claude holds the single turn slot", func() bool {
		runner.mu.Lock()
		defer runner.mu.Unlock()
		return runner.started == 1
	})
	if code, raw := h.api(t, http.MethodPost, base, map[string]any{"provider": "codex"}, &codex); code != http.StatusOK {
		t.Fatalf("add codex: %d %s", code, raw)
	}
	eventuallyApp(t, "codex waits for a slot", func() bool {
		for _, s := range h.app.projects[first.Project].n.Seats() {
			if s.ID == codex.ID {
				return s.Status == node.SeatRunning && s.TurnQueued
			}
		}
		return false
	})
	code, raw := h.do(t, http.MethodPost, "/join", jsonOf(t, map[string]any{"session_id": "s-1", "source": "claude", "folder": dir}), nil)
	var got joinResult
	if err := json.Unmarshal([]byte(raw), &got); code != http.StatusOK || err != nil {
		t.Fatalf("re-join: %d %s (%v)", code, raw, err)
	}
	if !strings.Contains(raw, `"turn_queued":true`) {
		t.Fatalf("raw join lacks turn_queued: %s", raw)
	}
	var foundClaude, foundCodex bool
	for _, p := range got.Participants {
		switch p.Seat {
		case claude.ID:
			foundClaude = true
			if p.Status != node.SeatRunning || p.TurnQueued {
				t.Fatalf("running seat marked queued: %+v", p)
			}
		case codex.ID:
			foundCodex = true
			if p.Status != node.SeatRunning || !p.TurnQueued {
				t.Fatalf("queued seat missing turn_queued: %+v", p)
			}
		}
	}
	if !foundClaude || !foundCodex {
		t.Fatalf("participants %+v", got.Participants)
	}
}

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
