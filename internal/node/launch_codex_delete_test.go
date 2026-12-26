package node

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// codexHome is a fake codex app-server 0.180 with threads.
type codexHome struct {
	threads map[string]map[string]any   // thread/read
	turns   map[string][]map[string]any // oldest first
	listed  []map[string]any            // the search of the orphan sweep
	// archived threads; attached, queued: one of each to the thread.
	archived, attached, queued map[string]bool
	refuse                     map[string]string // a thread's archive and delete
	unknown                    string            // a method this Codex lacks
	pageSize                   int
	changes                    []string // the archive and delete requests
	stray                      bool     // a thread without a parent is listed below others
}

const testPrompt = SeatIntroPrefix + "Codex» (Codex) в разговоре проекта"

func userMessage(texts ...string) map[string]any {
	content := []any{}
	for _, s := range texts {
		content = append(content, map[string]any{"type": "text", "text": s})
	}
	return map[string]any{"type": "userMessage", "content": content}
}

func turnOfItems(id string, at int64, items ...map[string]any) map[string]any {
	items = append(items, map[string]any{"type": "reasoning", "content": []string{"hm"}}, map[string]any{"type": "agentMessage", "text": "ok"})
	return map[string]any{"id": id, "rootTurnId": id, "status": "completed", "itemsView": "full", "startedAt": at, "completedAt": at, "items": items}
}

func ourTurn(id string, at int64) map[string]any { return turnOfItems(id, at, userMessage(testPrompt)) }

func personTurn(id string, at int64) map[string]any {
	return turnOfItems(id, at, userMessage("почини тесты"))
}

func childTurn(id, root string, at int64, items ...map[string]any) map[string]any {
	t := turnOfItems(id, at, items...)
	t["rootTurnId"] = root
	return t
}

func (h *codexHome) add(id, parent string, turns ...map[string]any) {
	if h.threads == nil {
		h.threads, h.turns, h.archived = map[string]map[string]any{}, map[string][]map[string]any{}, map[string]bool{}
	}
	h.threads[id] = map[string]any{"id": id, "updatedAt": 1, "recencyAt": nil, "status": map[string]any{"type": "notLoaded"}, "parentThreadId": nil}
	if parent != "" {
		h.threads[id]["parentThreadId"] = parent
	}
	h.turns[id] = append(h.turns[id], turns...)
}

// below is the threads below id.
func (h *codexHome) below(id string) (out []string) {
	for kid, t := range h.threads {
		if t["parentThreadId"] == id {
			out = append(append(out, kid), h.below(kid)...)
		}
	}
	slices.Sort(out)
	return out
}

func (h *codexHome) list(p map[string]any) []map[string]any {
	if s, ok := p["searchTerm"]; ok {
		if kinds, _ := p["sourceKinds"].([]any); s != "agent-link: вы — агент" || !slices.Equal(kinds, []any{"cli", "vscode", "exec"}) {
			return nil
		}
		return h.listed
	}
	var ids []string
	if v, ok := p["includedThreadIds"].([]any); ok && h.threads[v[0].(string)] != nil { //nolint:forcetypeassert // the test's own request
		ids = []string{v[0].(string)} //nolint:forcetypeassert // the test's own request
	}
	if v, ok := p["ancestorThreadId"].(string); ok {
		ids = h.below(v)
	}
	if v, ok := p["attachedToThreadId"].(string); ok && h.attached[v] {
		return []map[string]any{{"id": "side"}}
	}
	var out []map[string]any
	if _, ok := p["ancestorThreadId"]; ok && h.stray {
		out = append(out, h.threads["neighbour"])
	}
	for _, id := range ids {
		if h.archived[id] == (p["archived"] == true) {
			out = append(out, h.threads[id])
		}
	}
	return out
}

func (h *codexHome) answer(method, id string, p map[string]any) (any, string) {
	page := func(all []map[string]any, size int) any {
		cursor, _ := p["cursor"].(string)
		from, _ := strconv.Atoi(cursor)
		to, next := len(all), any(nil)
		if from+size < to {
			to = from + size
			next = strconv.Itoa(to)
		}
		return map[string]any{"data": all[from:to], "nextCursor": next}
	}
	if method == h.unknown {
		return nil, "Invalid request: unknown variant `" + method + "`, expected one of `initialize`"
	}
	if id != "" && h.threads[id] == nil {
		return nil, "thread not loaded: " + id
	}
	switch method {
	case "thread/read":
		return map[string]any{"thread": h.threads[id]}, ""
	case "thread/list":
		return page(h.list(p), max(h.pageSize, 1)), ""
	case "thread/turns/list":
		turns := slices.Clone(h.turns[id])
		slices.Reverse(turns)
		return page(turns, 1), ""
	case "thread/queue/list":
		if h.archived[id] {
			return nil, "session " + id + " is archived"
		}
		var q []map[string]any
		if h.queued[id] {
			q = append(q, map[string]any{"id": "q"})
		}
		return page(q, 1), ""
	case "thread/archive", "thread/delete":
		h.changes = append(h.changes, method+":"+id)
		if why := h.refuse[id]; why != "" {
			return nil, why
		}
		if method == "thread/archive" {
			h.archived[id] = true
			return map[string]any{}, ""
		}
		for _, id := range append(h.below(id), id) {
			delete(h.threads, id)
		}
	}
	return map[string]any{}, ""
}

// serve runs fn against the home's app-server.
func (h *codexHome) serve(t *testing.T, fn func(ctx context.Context, r io.Reader, w io.Writer) error) error {
	t.Helper()
	sr, cw := io.Pipe()
	cr, sw := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = sw.Close() }()
		sc := bufio.NewScanner(sr)
		enc := json.NewEncoder(sw)
		for sc.Scan() {
			var m struct {
				ID     any            `json:"id"`
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				t.Errorf("bad json %q", sc.Text())
				return
			}
			if m.ID == nil {
				continue
			}
			id, _ := m.Params["threadId"].(string)
			res, fail := h.answer(m.Method, id, m.Params)
			if fail != "" {
				_ = enc.Encode(map[string]any{"id": m.ID, "error": map[string]any{"code": -32600, "message": fail}})
				continue
			}
			_ = enc.Encode(map[string]any{"id": m.ID, "result": res})
		}
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	err := fn(ctx, cr, cw)
	_ = cw.Close()
	<-done
	return err
}

// CodexDelete deletes a thread that agent-link alone used, with all below it,
// and nothing else: each case but the first few breaks one condition.
func TestCodexDelete(t *testing.T) {
	now := time.Now()
	old, limit := now.Add(-40*24*time.Hour).Unix(), now.Add(-30*24*time.Hour)
	upgraded := time.Unix(old, 0).Add(time.Hour)
	yes := func() bool { return true }
	ask := map[string]any{"type": "collabAgentToolCall", "prompt": "проверь"}
	type home = *codexHome
	// The base: thread "dead" of two recorded turns, the second with a child of
	// both kinds and a grandchild, beside a person's thread.
	base := func() (*codexHome, ThreadEntry) {
		h := &codexHome{refuse: map[string]string{}, attached: map[string]bool{}, queued: map[string]bool{}}
		h.add("dead", "", ourTurn("t1", old), turnOfItems("t2", old, userMessage(WakePromptPrefix+"1). …"), ask,
			map[string]any{"type": "commandExecution", "source": "agent"}))
		h.add("kid", "dead", childTurn("k1", "t2", old, userMessage("проверь"), map[string]any{"type": "collabAgentToolCall", "prompt": "глубже"}))
		h.add("kid2", "dead", childTurn("k2", "t2", old))
		h.add("grandkid", "kid", childTurn("g1", "t2", old, userMessage("глубже")))
		h.add("neighbour", "", personTurn("n1", old))
		return h, ThreadEntry{Turns: []string{"t1", "t2"}}
	}
	const deleted, kept, theirs = "deleted", "kept", "theirs"
	for name, c := range map[string]struct {
		change func(h home, e *ThreadEntry)
		claim  ArchiveClaim
		still  func() bool
		want   string
		err    string // of a kept thread; "": none
	}{
		"dead":                                {want: deleted},
		"archived":                            {change: func(h home, e *ThreadEntry) { e.Archived = true; h.archived["dead"], h.archived["kid"] = true, true }, want: deleted},
		"from before the turns were recorded": {change: func(_ home, e *ThreadEntry) { *e = ThreadEntry{Before: upgraded} }, want: deleted},
		"gone already":                        {change: func(h home, _ *ThreadEntry) { delete(h.threads, "dead") }, want: deleted},

		"a person's turn": {change: func(h home, _ *ThreadEntry) { h.add("dead", "", personTurn("p", old)) }, want: theirs},
		"a person's turn between, before the record": {change: func(h home, e *ThreadEntry) {
			*e = ThreadEntry{Before: upgraded}
			h.turns["dead"] = slices.Insert(h.turns["dead"], 1, personTurn("p", old))
		}, want: theirs},
		// An edited copy of agent-link's own prompt, or another instance's turn.
		"an unrecorded turn with a seat's prompt": {change: func(h home, _ *ThreadEntry) { h.add("dead", "", ourTurn("p", old)) }, want: theirs},
		"the same since the record began": {change: func(h home, e *ThreadEntry) {
			e.Before = upgraded
			h.add("dead", "", ourTurn("p", upgraded.Add(time.Hour).Unix()))
		}, want: theirs},
		"a person steered a turn": {change: func(h home, _ *ThreadEntry) {
			h.turns["dead"][0] = turnOfItems("t1", old, userMessage(testPrompt), userMessage("нет, иначе"))
		}, want: theirs},
		"a person's text joined to a prompt": {change: func(h home, _ *ThreadEntry) {
			h.turns["dead"][0] = turnOfItems("t1", old, userMessage(testPrompt, "и ещё"))
		}, want: theirs},
		"a person's shell command": {change: func(h home, _ *ThreadEntry) {
			h.turns["dead"][0] = turnOfItems("t1", old, userMessage(testPrompt), map[string]any{"type": "commandExecution", "source": "userShell"})
		}, want: theirs},
		"a person's review": {change: func(h home, _ *ThreadEntry) {
			h.turns["dead"][0] = turnOfItems("t1", old, map[string]any{"type": "enteredReviewMode"})
		}, want: theirs},
		"a person's turn in a child":      {change: func(h home, _ *ThreadEntry) { h.add("kid", "dead", personTurn("p", old)) }, want: theirs},
		"a person's turn in a grandchild": {change: func(h home, _ *ThreadEntry) { h.add("grandkid", "kid", personTurn("p", old)) }, want: theirs},

		"a person may have steered a child": {change: func(h home, _ *ThreadEntry) {
			h.add("kid2", "dead", childTurn("k3", "t2", old, userMessage("нет, иначе")))
		}, want: kept, err: "no agent is known"},
		"a child's turn without a root": {change: func(h home, _ *ThreadEntry) { h.turns["kid"][0]["rootTurnId"] = nil }, want: kept, err: "no root"},
		"a tool's output started a turn": {change: func(h home, _ *ThreadEntry) {
			h.turns["dead"][0] = turnOfItems("t1", old, map[string]any{"type": "functionCallOutput"})
		}, want: kept, err: "tool's output"},
		"an old turn without a prompt": {change: func(h home, e *ThreadEntry) {
			*e = ThreadEntry{Before: upgraded}
			h.turns["dead"][0] = turnOfItems("t1", old)
		}, want: kept, err: "no prompt"},
		"an old turn without a time": {change: func(h home, e *ThreadEntry) {
			*e = ThreadEntry{Before: upgraded}
			h.turns["dead"][0]["startedAt"] = nil
		}, want: kept, err: "no time"},
		"no turns":              {change: func(h home, _ *ThreadEntry) { h.turns["dead"] = nil }, want: kept, err: "no turns"},
		"a turn runs":           {change: func(h home, _ *ThreadEntry) { h.turns["dead"][1]["status"] = "inProgress" }, want: kept, err: "inProgress"},
		"a child's turn runs":   {change: func(h home, _ *ThreadEntry) { h.turns["kid"][0]["status"] = "inProgress" }, want: kept, err: "inProgress"},
		"items not shown":       {change: func(h home, _ *ThreadEntry) { h.turns["dead"][1]["itemsView"] = "summary" }, want: kept, err: "summary"},
		"active":                {change: func(h home, _ *ThreadEntry) { h.threads["dead"]["status"] = map[string]any{"type": "active"} }, want: kept, err: "active"},
		"unknown state":         {change: func(h home, _ *ThreadEntry) { h.threads["kid"]["status"] = map[string]any{"type": "new"} }, want: kept, err: `"new"`},
		"brought back by hand":  {change: func(_ home, e *ThreadEntry) { e.Archived = true }, want: kept, err: "brought back"},
		"a queued prompt":       {change: func(h home, _ *ThreadEntry) { h.queued["dead"] = true }, want: kept, err: "queued"},
		"queued in a child":     {change: func(h home, _ *ThreadEntry) { h.queued["kid"] = true }, want: kept, err: "queued"},
		"an attached thread":    {change: func(h home, _ *ThreadEntry) { h.attached["dead"] = true }, want: kept, err: "attached"},
		"a stranger below it":   {change: func(h home, _ *ThreadEntry) { h.stray = true }, want: kept, err: "not below"},
		"open elsewhere":        {change: func(h home, _ *ThreadEntry) { h.refuse["dead"] = "thread kid already has an active writer" }, want: kept, err: "active writer"},
		"forked":                {change: func(h home, _ *ThreadEntry) { h.refuse["dead"] = "forked history still references it" }, want: kept, err: "forked history"},
		"used since":            {change: func(h home, _ *ThreadEntry) { h.threads["dead"]["updatedAt"] = now.Unix() }, want: kept},
		"a child used since":    {change: func(h home, _ *ThreadEntry) { h.turns["grandkid"][0]["completedAt"] = now.Unix() }, want: kept},
		"claimed by a join":     {claim: func(string) (func(), bool) { return nil, false }, want: kept},
		"no longer dead":        {still: func() bool { return false }, want: kept},
		"codex without delete":  {change: func(h home, _ *ThreadEntry) { h.unknown = "thread/delete" }, want: kept, err: ErrCodexOld.Error()},
		"codex without queries": {change: func(h home, _ *ThreadEntry) { h.unknown = "thread/turns/list" }, want: kept, err: ErrCodexOld.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			h, e := base()
			if c.change != nil {
				c.change(h, &e)
			}
			if c.claim == nil {
				c.claim = anyClaim
			}
			if c.still == nil {
				c.still = yes
			}
			rec := openRecord(t, filepath.Join(t.TempDir(), "r.json"))
			rec.entries["dead"] = e
			var gone bool
			err := h.serve(t, func(ctx context.Context, r io.Reader, w io.Writer) (err error) {
				gone, err = CodexDelete(ctx, r, w, "1.0", "dead", rec, limit, c.claim, c.still)
				return err
			})
			_, there := h.threads["dead"]
			_, kid := h.threads["kid"]
			if want := c.want == deleted; gone != want || there == want || h.threads["neighbour"] == nil {
				t.Fatalf("gone %v, there %v, kid %v, err %v, requests %v", gone, there, kid, err, h.changes)
			}
			switch c.want {
			case theirs:
				if !errors.Is(err, errForeignTurn) || len(recorded(t, rec)) != 0 || len(h.changes) != 0 {
					t.Fatalf("err %v, recorded %v, requests %v", err, recorded(t, rec), h.changes)
				}
				rec.setSeated(time.Time{}, "dead") // a seat still has it
				rec.addTurn("dead", "t9")
				rec.Drop("dead")
				rec.setSeated(time.Time{}, "dead")
				if got := recorded(t, openRecord(t, rec.path)); len(got) != 0 {
					t.Fatalf("a person's thread came back: %v", got)
				}
			case kept:
				if (err == nil) != (c.err == "") || err != nil && !strings.Contains(err.Error(), c.err) || len(recorded(t, rec)) != 1 {
					t.Fatalf("err %v, recorded %v", err, recorded(t, rec))
				}
				if c.err != "forked history" && c.err != "active writer" && c.err != ErrCodexOld.Error() && len(h.changes) != 0 {
					t.Fatalf("requests %v", h.changes)
				}
			}
		})
	}
}

// Without a record, or off it, nothing is archived or deleted.
func TestCodexOffRecord(t *testing.T) {
	h := &codexHome{}
	h.add("other", "", ourTurn("t1", 1))
	for _, rec := range []*ThreadRecord{nil, openRecord(t, filepath.Join(t.TempDir(), "r.json")), openRecord(t, t.TempDir())} {
		err := h.serve(t, func(ctx context.Context, r io.Reader, w io.Writer) error {
			_, err := CodexDelete(ctx, r, w, "1.0", "other", rec, time.Now(), anyClaim, func() bool { return true })
			return err
		})
		archive := h.serve(t, func(ctx context.Context, r io.Reader, w io.Writer) error {
			return CodexArchive(ctx, r, w, "1.0", []string{"other"}, rec, anyClaim)
		})
		if err == nil || errors.Is(err, errForeignTurn) || archive == nil || len(h.changes) != 0 {
			t.Fatalf("delete: %v, archive: %v, requests %v", err, archive, h.changes)
		}
	}
}
