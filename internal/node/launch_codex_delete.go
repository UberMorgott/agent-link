package node

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
)

// Whose a Codex thread is. Archiving takes a thread, and deleting destroys it,
// with every thread below it, so both ask first whether all of them hold
// agent-link's work alone (codexConn.own), from what codex app-server (0.180)
// says of their turns:
//
//   - A turn of the thread is agent-link's when its id is on record
//     (ThreadEntry.Turns), or, for one from before turns were recorded, when
//     its prompt is one agent-link writes (seatPrompt). Any other turn is a
//     person's.
//   - So is a turn of agent-link's that a person steered (one more user
//     message) and a shell command or a review of theirs.
//   - A turn of a thread below is agent-link's when the turn at its root
//     (rootTurnId: a turn a person starts there is its own root) is, and its
//     user messages are what the agents above asked (collabAgentToolCall).
//
// The thread is then the person's for good (ThreadRecord.Disown). What cannot be
// told is an error: the thread stays as it is, for a later try. Codex itself
// refuses to delete or archive a thread that is open elsewhere, and to delete
// one with a fork, before it touches anything of the tree.

var (
	// errForeignTurn: a person used the thread.
	errForeignTurn = errors.New("a person used the thread")
	// errThreadGone: Codex has no such thread.
	errThreadGone = errors.New("no such thread")
	// ErrCodexOld: this Codex lacks a request the check or the deletion needs.
	ErrCodexOld = errors.New("codex is too old")
)

// seatPrompt reports whether text is a prompt agent-link writes for a seat's
// turn (seatIntro, wakePrompt).
func seatPrompt(text string) bool {
	return strings.HasPrefix(text, SeatIntroPrefix) || strings.HasPrefix(text, WakePromptPrefix)
}

type codexThread struct {
	ID        string  `json:"id"`
	Parent    *string `json:"parentThreadId"`
	UpdatedAt int64   `json:"updatedAt"`
	RecencyAt int64   `json:"recencyAt"`
	Status    struct {
		Type string `json:"type"`
	} `json:"status"`
}

type codexTurn struct {
	ID          string  `json:"id"`
	Root        *string `json:"rootTurnId"`
	Status      string  `json:"status"`
	ItemsView   string  `json:"itemsView"`
	StartedAt   int64   `json:"startedAt"`
	CompletedAt int64   `json:"completedAt"`
	Items       []struct {
		Type    string          `json:"type"`
		Source  json.RawMessage `json:"source"`  // commandExecution
		Content json.RawMessage `json:"content"` // userMessage
		Prompt  json.RawMessage `json:"prompt"`  // collabAgentToolCall
	} `json:"items"`
}

// ask is call; an error that says the request is unknown is ErrCodexOld.
func (c *codexConn) ask(method string, params, result any) error {
	err := c.call(method, params, result)
	if err != nil && strings.Contains(err.Error(), "unknown variant") {
		return fmt.Errorf("%w: %w", ErrCodexOld, err)
	}
	return err
}

// codexPages reads every page of a list request.
func codexPages[T any](c *codexConn, method string, params map[string]any) ([]T, error) {
	var out []T
	for {
		var page struct {
			Data []T     `json:"data"`
			Next *string `json:"nextCursor"`
		}
		if err := c.ask(method, params, &page); err != nil {
			return nil, err
		}
		out = append(out, page.Data...)
		if page.Next == nil || *page.Next == "" {
			return out, nil
		}
		if params["cursor"] == *page.Next {
			return nil, fmt.Errorf("codex %s: its pages do not end", method)
		}
		params["cursor"] = *page.Next
	}
}

// threadsBy lists the threads, archived or not, that filter picks.
func (c *codexConn) threadsBy(archived bool, filter string, value any) ([]codexThread, error) {
	return codexPages[codexThread](c, "thread/list", map[string]any{filter: value, "archived": archived, "limit": 100,
		"modelProviders": []string{}, "sourceKinds": []string{"cli", "vscode", "exec", "appServer", "subAgent", "subAgentReview",
			"subAgentCompact", "subAgentThreadSpawn", "subAgentOther", "unknown"}})
}

// own checks that thread id, recorded as e, and all below it hold agent-link's
// work alone, that none of it runs or waits, and returns when the last of it
// was; errForeignTurn, errThreadGone, or why it cannot be told.
func (c *codexConn) own(id string, e ThreadEntry) (last time.Time, err error) {
	var read struct {
		Thread codexThread `json:"thread"`
	}
	if err := c.ask("thread/read", map[string]any{"threadId": id}, &read); err != nil {
		if strings.Contains(err.Error(), "thread not loaded: "+id) { // codex 0.180's only sign of it
			return last, errThreadGone
		}
		return last, err
	}
	if read.Thread.ID != id {
		return last, errors.New("codex answered for another thread")
	}
	tree, open := []codexThread{read.Thread}, []string{}
	below := []string{id}
	isArchived := false
	for _, archived := range []bool{false, true} {
		same, err := c.threadsBy(archived, "includedThreadIds", []string{id})
		if err != nil {
			return last, err
		}
		if slices.ContainsFunc(same, func(t codexThread) bool { return t.ID == id }) {
			isArchived = archived
		}
		kids, err := c.threadsBy(archived, "ancestorThreadId", id)
		if err != nil {
			return last, err
		}
		for _, t := range kids {
			tree, below = append(tree, t), append(below, t.ID)
			if !archived {
				open = append(open, t.ID)
			}
		}
		attached, err := c.threadsBy(archived, "attachedToThreadId", id)
		if err != nil {
			return last, err
		}
		if len(attached) > 0 {
			return last, errors.New("a thread is attached to it")
		}
	}
	if !isArchived {
		if e.Archived {
			return last, errors.New("it was brought back from the archive")
		}
		open = append(open, id)
	}
	for _, id := range open { // an archived thread has no queue
		queued, err := codexPages[json.RawMessage](c, "thread/queue/list", map[string]any{"threadId": id})
		if err != nil {
			return last, err
		}
		if len(queued) > 0 {
			return last, errors.New("a prompt is queued in it")
		}
	}
	turns := make([][]codexTurn, len(tree))
	asked := map[string]bool{}
	var at int64
	for i, t := range tree {
		if t.Status.Type != "notLoaded" && t.Status.Type != "idle" {
			return last, fmt.Errorf("thread %s is %q", t.ID, t.Status.Type)
		}
		if i > 0 && (t.Parent == nil || !slices.Contains(below, *t.Parent)) {
			return last, fmt.Errorf("thread %s is not below it", t.ID)
		}
		if turns[i], err = codexPages[codexTurn](c, "thread/turns/list", map[string]any{"threadId": t.ID, "itemsView": "full", "limit": 20}); err != nil {
			return last, err
		}
		at = max(at, t.UpdatedAt, t.RecencyAt)
		for _, turn := range turns[i] {
			at = max(at, turn.StartedAt, turn.CompletedAt)
			if turn.Status != "completed" && turn.Status != "interrupted" && turn.Status != "failed" || turn.ItemsView != "full" {
				return last, fmt.Errorf("turn %s is %q (%s)", turn.ID, turn.Status, turn.ItemsView)
			}
			for _, it := range turn.Items {
				var prompt string
				if it.Type == "collabAgentToolCall" && json.Unmarshal(it.Prompt, &prompt) == nil {
					asked[prompt] = true
				}
			}
		}
	}
	if len(turns[0]) == 0 || at == 0 {
		return last, errors.New("it shows no turns")
	}
	ours := map[string]bool{}
	for _, t := range e.Turns {
		ours[t] = true
	}
	var unsure error
	for i := range tree {
		for _, turn := range turns[i] {
			err := turn.own(i == 0, e.Before, ours, asked)
			if errors.Is(err, errForeignTurn) {
				return last, err
			}
			unsure = cmp.Or(unsure, err)
		}
	}
	return time.Unix(at, 0), unsure
}

// own checks one turn, of the recorded thread (top) or of one below it; it adds
// a turn from before the record to ours.
func (t codexTurn) own(top bool, before time.Time, ours, asked map[string]bool) error {
	foreign := fmt.Errorf("%w: turn %s", errForeignTurn, t.ID)
	var texts []string
	for _, it := range t.Items {
		switch it.Type {
		case "enteredReviewMode":
			return foreign
		case "commandExecution":
			if string(it.Source) == `"userShell"` {
				return foreign
			}
		case "functionCallOutput": // a tool result somebody started or steered a turn with
			return fmt.Errorf("turn %s: somebody sent it a tool's output", t.ID)
		case "userMessage":
			var content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			if err := json.Unmarshal(it.Content, &content); err != nil {
				return fmt.Errorf("turn %s: %w", t.ID, err)
			}
			if len(content) != 1 || content[0].Type != "text" {
				return foreign // agent-link and agents send one text
			}
			texts = append(texts, content[0].Text)
		}
	}
	if !top {
		switch {
		case t.Root == nil:
			return fmt.Errorf("turn %s names no root", t.ID)
		case !ours[*t.Root]:
			return foreign
		case slices.ContainsFunc(texts, func(s string) bool { return !asked[s] }):
			return fmt.Errorf("turn %s has a message no agent is known to have sent", t.ID)
		}
		return nil
	}
	if slices.ContainsFunc(texts, func(s string) bool { return !seatPrompt(s) }) {
		return foreign
	}
	if ours[t.ID] {
		return nil
	}
	switch {
	case before.IsZero():
		return foreign
	case t.StartedAt == 0:
		return fmt.Errorf("turn %s has no time", t.ID)
	case time.Unix(t.StartedAt, 0).After(before):
		return foreign
	case len(texts) == 0:
		return fmt.Errorf("turn %s has no prompt", t.ID)
	}
	ours[t.ID] = true
	return nil
}

// ownRecorded is own for a thread on record; a person's leaves the record.
func (c *codexConn) ownRecorded(id string, rec *ThreadRecord) (time.Time, error) {
	if rec == nil {
		return time.Time{}, errors.New("no record of the seats' threads")
	}
	threads, err := rec.Threads()
	if err != nil {
		return time.Time{}, err
	}
	e, ok := threads[id]
	if !ok {
		return time.Time{}, errors.New("not on record")
	}
	last, err := c.own(id, e)
	if errors.Is(err, errForeignTurn) {
		rec.Disown(id)
	}
	return last, err
}

// CodexDelete deletes, through a codex app-server connection, the recorded
// thread id and all below it when they hold agent-link's work alone (own) and
// nothing happened there since before; still is asked right before the request.
// It reports whether the thread is gone.
func CodexDelete(ctx context.Context, r io.Reader, w io.Writer, version, id string, rec *ThreadRecord, before time.Time, claim ArchiveClaim, still func() bool) (bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	c := newCodexConn(ctx, r, w)
	if err := c.initialize(version, true); err != nil {
		return false, err
	}
	release, ok := claim(id)
	if !ok {
		return false, nil
	}
	defer release()
	last, err := c.ownRecorded(id, rec)
	if errors.Is(err, errThreadGone) {
		return true, nil
	}
	if err != nil || !last.Before(before) || !still() {
		return false, err
	}
	var none struct{}
	err = c.ask("thread/delete", map[string]any{"threadId": id}, &none)
	return err == nil, err
}

// DeleteSession deletes the seat's Codex thread id (CodexDelete).
func (l DesktopLauncher) DeleteSession(ctx context.Context, id string, before time.Time, claim ArchiveClaim, still func() bool) (bool, error) {
	var deleted bool
	err := l.codexServer(ctx, func(ctx context.Context, r io.Reader, w io.Writer) error {
		var err error
		deleted, err = CodexDelete(ctx, r, w, l.Version, id, l.Threads, before, claim, still)
		return err
	})
	return deleted, err
}
