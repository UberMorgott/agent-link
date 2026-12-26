package node

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"time"
)

// Whose a Codex thread is. Archiving takes a thread, and deleting destroys it,
// with every thread below it, so both ask first whose work they hold
// (codexConn.own), from what codex app-server (0.180) says of their turns:
//
//   - agent-link's: every turn has its id on record (ThreadEntry.Turns), or is a
//     subagent's below such a turn (rootTurnId) with no user message but what the
//     agents above sent (collabAgentToolCall).
//   - a person's: a turn or a message that agent-link does not write (oursLooking),
//     a shell command, a review, a turn started in a subagent's thread. The thread
//     is theirs for good (ThreadRecord.Disown): neither archived nor deleted.
//   - unsure (errUnsure): all the rest, such as a turn off the record with a prompt
//     like agent-link's, which a person may have edited or sent again. A text
//     proves nothing, so the thread is archived, which can be undone, and never
//     deleted (ThreadEntry.Keep).
//
// Any other error (a turn runs, a prompt is queued) leaves the thread as it is for
// a later try. Codex itself refuses to delete or archive a thread that is open
// elsewhere, and to delete one with a fork, before it touches anything of the tree.

var (
	// errForeignTurn: a person used the thread.
	errForeignTurn = errors.New("a person used the thread")
	// errUnsure: nobody can tell whether agent-link alone used the thread.
	errUnsure = errors.New("agent-link may not be the only one who used the thread")
	// errThreadGone: Codex has no such thread.
	errThreadGone = errors.New("no such thread")
	// ErrCodexOld: this Codex lacks a request the check or the deletion needs.
	ErrCodexOld = errors.New("codex is too old")
)

// oursLooking reports whether text begins like every prompt of agent-link.
func oursLooking(text string) bool { return strings.HasPrefix(text, "agent-link: ") }

type codexThread struct {
	ID        string  `json:"id"`
	Parent    *string `json:"parentThreadId"`
	UpdatedAt int64   `json:"updatedAt"`
	RecencyAt int64   `json:"recencyAt"`
	Status    struct {
		Type string `json:"type"`
	} `json:"status"`
	Archived bool `json:"-"` // the list it is in
}

type codexTurn struct {
	ID        string  `json:"id"`
	Root      *string `json:"rootTurnId"`
	Status    string  `json:"status"`
	ItemsView string  `json:"itemsView"`
	Items     []struct {
		Type    string          `json:"type"`
		Source  json.RawMessage `json:"source"`  // commandExecution
		Content json.RawMessage `json:"content"` // userMessage
		// collabAgentToolCall
		Prompt    json.RawMessage `json:"prompt"`
		Status    string          `json:"status"`
		Receivers []string        `json:"receiverThreadIds"`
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

// tree reads thread id and all below it, itself first; an error when its state
// forbids to touch it.
func (c *codexConn) tree(id string) ([]codexThread, error) {
	var read struct {
		Thread codexThread `json:"thread"`
	}
	if err := c.ask("thread/read", map[string]any{"threadId": id}, &read); err != nil {
		if strings.Contains(err.Error(), "thread not loaded: "+id) { // codex 0.180's only sign of it
			return nil, errThreadGone
		}
		return nil, err
	}
	if read.Thread.ID != id {
		return nil, errors.New("codex answered for another thread")
	}
	tree, ids := []codexThread{read.Thread}, []string{id}
	for _, archived := range []bool{false, true} {
		same, err := c.threadsBy(archived, "includedThreadIds", []string{id})
		if err != nil {
			return nil, err
		}
		if slices.ContainsFunc(same, func(t codexThread) bool { return t.ID == id }) {
			tree[0].Archived = archived
		}
		kids, err := c.threadsBy(archived, "ancestorThreadId", id)
		if err != nil {
			return nil, err
		}
		for _, t := range kids {
			t.Archived = archived
			tree, ids = append(tree, t), append(ids, t.ID)
		}
		attached, err := c.threadsBy(archived, "attachedToThreadId", id)
		if err != nil {
			return nil, err
		}
		if len(attached) > 0 {
			return nil, errors.New("a thread is attached to it")
		}
	}
	for i, t := range tree {
		if t.Status.Type != "notLoaded" {
			return nil, fmt.Errorf("thread %s is %q", t.ID, t.Status.Type)
		}
		if i > 0 && (t.Parent == nil || !slices.Contains(ids, *t.Parent)) {
			return nil, fmt.Errorf("thread %s is not below it", t.ID)
		}
		if t.Archived { // it has no queue
			continue
		}
		queued, err := codexPages[json.RawMessage](c, "thread/queue/list", map[string]any{"threadId": t.ID})
		if err != nil {
			return nil, err
		}
		if len(queued) > 0 {
			return nil, errors.New("a prompt is queued in it")
		}
	}
	return tree, nil
}

// own checks that the threads of tree, whose first is recorded with turns, hold
// agent-link's work alone and that none of it runs: nil, errForeignTurn,
// errUnsure, or why it cannot be told now.
func (c *codexConn) own(tree []codexThread, recorded []string) error {
	ours := map[string]bool{}
	for _, t := range recorded {
		ours[t] = true
	}
	turns := make([][]codexTurn, len(tree))
	asked := map[agentText]int{} // how often agents of the tree sent it
	for i, t := range tree {
		var err error
		if turns[i], err = codexPages[codexTurn](c, "thread/turns/list", map[string]any{"threadId": t.ID, "itemsView": "full", "limit": 20}); err != nil {
			return err
		}
		for _, turn := range turns[i] {
			if turn.Status != "completed" && turn.Status != "interrupted" && turn.Status != "failed" || turn.ItemsView != "full" {
				return fmt.Errorf("turn %s is %q (%s)", turn.ID, turn.Status, turn.ItemsView)
			}
			for _, it := range turn.Items {
				var prompt string
				if it.Type == "collabAgentToolCall" && it.Status == "completed" && json.Unmarshal(it.Prompt, &prompt) == nil {
					for _, to := range it.Receivers {
						asked[agentText{to, prompt}]++
					}
				}
			}
		}
	}
	var unsure error
	if len(turns[0]) == 0 {
		unsure = fmt.Errorf("%w: it shows no turns", errUnsure)
	}
	for i := range tree {
		for _, turn := range turns[i] {
			err := turn.own(tree[i].ID, i == 0, ours, asked)
			if err != nil && !errors.Is(err, errUnsure) {
				return err
			}
			unsure = cmp.Or(unsure, err)
		}
	}
	return unsure
}

// agentText is a text one agent of a tree sent to the thread of another.
type agentText struct{ to, text string }

// own checks one turn of thread id, the recorded one (top) or one below it.
func (t codexTurn) own(id string, top bool, ours map[string]bool, asked map[agentText]int) error {
	foreign := fmt.Errorf("%w: turn %s", errForeignTurn, t.ID)
	unsure := func(why string) error { return fmt.Errorf("%w: turn %s %s", errUnsure, t.ID, why) }
	var texts []string
	output := false
	for _, it := range t.Items {
		switch it.Type {
		case "enteredReviewMode":
			return foreign
		case "commandExecution":
			if string(it.Source) == `"userShell"` {
				return foreign
			}
		case "functionCallOutput": // a tool result somebody started or steered a turn with
			output = true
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
	root := t.ID
	if !top {
		switch {
		case t.Root == nil:
			return unsure("names no root")
		case *t.Root == t.ID:
			return foreign
		}
		root = *t.Root
	} else if slices.ContainsFunc(texts, func(s string) bool { return !oursLooking(s) }) {
		return foreign
	}
	switch {
	case !ours[root]:
		return unsure("is not on record")
	case output:
		return unsure("got a tool's output from somebody")
	case top && len(texts) > 1:
		return unsure("got one more message")
	case top:
		return nil
	}
	for _, s := range texts {
		got := agentText{id, s}
		if asked[got]--; asked[got] < 0 {
			return unsure("has a message no agent is known to have sent")
		}
	}
	return nil
}

// ownRecorded is own for a thread on record, with its entry and its tree; a
// person's leaves the record.
func (c *codexConn) ownRecorded(id string, rec *ThreadRecord) (e ThreadEntry, tree []codexThread, err error) {
	if rec == nil {
		return e, nil, errors.New("no record of the seats' threads")
	}
	threads, err := rec.Threads()
	if err != nil {
		return e, nil, err
	}
	e, ok := threads[id]
	if !ok {
		return e, nil, errors.New("not on record")
	}
	if tree, err = c.tree(id); err != nil {
		return e, nil, err
	}
	if err = c.own(tree, e.Turns); errors.Is(err, errForeignTurn) {
		_ = rec.Disown(id) // not on disk: Threads fails until it is
	}
	return e, tree, err
}

// CodexDelete deletes, through a codex app-server connection, the thread id that
// agent-link archived (ThreadEntry.Archived), with all below it, when they hold
// agent-link's work alone (own) and nobody took them back; still is asked right
// before the request. It reports whether the thread is gone. The caller holds the
// thread's claim.
func CodexDelete(ctx context.Context, r io.Reader, w io.Writer, version, id string, rec *ThreadRecord, still func() bool) (bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	c := newCodexConn(ctx, r, w)
	if err := c.initialize(version, true); err != nil {
		return false, err
	}
	e, tree, err := c.ownRecorded(id, rec)
	switch {
	case errors.Is(err, errThreadGone):
		return true, nil
	case errors.Is(err, errUnsure):
		rec.setKeep(id)
		return false, err
	case err != nil:
		return false, err
	case e.Archived.IsZero():
		return false, errors.New("agent-link did not archive it")
	}
	for _, t := range tree {
		if !t.Archived || time.Unix(max(t.UpdatedAt, t.RecencyAt), 0).After(e.Archived) {
			_ = rec.Disown(id)
			return false, fmt.Errorf("%w: they brought %s back from the archive", errForeignTurn, t.ID)
		}
	}
	// A person may have used any of it while its turns were read: that changes what
	// the tree shows. Codex has no request that deletes only an unchanged tree, so
	// what happens during this second look (some local requests) is not seen. For
	// that a person has to take the thread out of the archive, run a turn and close
	// it in that time: while it is open Codex refuses the deletion.
	if now, err := c.tree(id); err != nil || !reflect.DeepEqual(now, tree) {
		return false, cmp.Or(err, errors.New("it changed while it was checked"))
	}
	if !still() {
		return false, nil
	}
	var none struct{}
	err = c.ask("thread/delete", map[string]any{"threadId": id}, &none)
	return err == nil, err
}

// DeleteSession deletes the seat's Codex thread id (CodexDelete).
func (l DesktopLauncher) DeleteSession(ctx context.Context, id string, still func() bool) (bool, error) {
	var deleted bool
	err := l.codexServer(ctx, func(ctx context.Context, r io.Reader, w io.Writer) error {
		var err error
		deleted, err = CodexDelete(ctx, r, w, l.Version, id, l.Threads, still)
		return err
	})
	return deleted, err
}
