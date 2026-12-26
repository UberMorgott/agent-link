package node

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"reflect"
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
	during                     func(method, id string)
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
	if h.during != nil {
		h.during(method, id)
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
		for _, id := range append(h.below(id), id) {
			if h.archived[id] = true; method == "thread/delete" {
				delete(h.threads, id)
			}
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

// CodexDelete deletes an archived thread that agent-link alone used, with all
// below it, and nothing else; CodexArchive also archives one that nobody can tell
// about. Each case but the first few breaks one condition.
func TestCodexDelete(t *testing.T) {
	now := time.Now()
	old, stamp := now.Add(-40*24*time.Hour).Unix(), now.Add(-8*24*time.Hour)
	send := func(status, to, text string) map[string]any {
		return map[string]any{"type": "collabAgentToolCall", "tool": "sendInput", "status": status, "receiverThreadIds": []string{to}, "prompt": text}
	}
	type home = *codexHome
	// The base: thread "dead" of two recorded turns, the second with a child of
	// both kinds and a grandchild, beside a person's thread.
	base := func(archived bool) (*codexHome, ThreadEntry) {
		h := &codexHome{refuse: map[string]string{}, attached: map[string]bool{}, queued: map[string]bool{}}
		h.add("dead", "", ourTurn("t1", old), turnOfItems("t2", old, userMessage("agent-link: новые сообщения (1). …"), send("completed", "kid", "проверь"),
			map[string]any{"type": "commandExecution", "source": "agent"}))
		h.add("kid", "dead", childTurn("k1", "t2", old, userMessage("проверь"), send("completed", "grandkid", "глубже")))
		h.add("kid2", "dead", childTurn("k2", "t2", old))
		h.add("grandkid", "kid", childTurn("g1", "t2", old, userMessage("глубже")))
		h.add("neighbour", "", personTurn("n1", old))
		e := ThreadEntry{Turns: []string{"t1", "t2"}}
		if archived {
			e.Archived, e.Counted = stamp, stamp
			for _, id := range []string{"dead", "kid", "kid2", "grandkid"} {
				h.archived[id] = true
			}
		}
		return h, e
	}
	// while runs f once, when the last turns are read: the thread's own were seen.
	while := func(h home, f func()) {
		h.during = func(method, id string) {
			if method == "thread/turns/list" && id != "dead" {
				h.during = nil
				f()
			}
		}
	}
	const deleted, kept, theirs, unsure = "deleted", "kept", "theirs", "unsure"
	for name, c := range map[string]struct {
		change func(h home, e *ThreadEntry)
		needed bool
		want   string
		err    string // of a kept thread; "": none
		delete bool   // the case is one of the deletion alone
	}{
		"dead":         {want: deleted},
		"gone already": {change: func(h home, _ *ThreadEntry) { delete(h.threads, "dead") }, want: deleted, delete: true},

		"a person's turn": {change: func(h home, _ *ThreadEntry) { h.add("dead", "", personTurn("p", old)) }, want: theirs},
		"a person's turn in a thread of 0.6.88": {change: func(h home, e *ThreadEntry) {
			e.Turns = nil
			h.turns["dead"] = slices.Insert(h.turns["dead"], 1, personTurn("p", old))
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

		// An edited or repeated copy of agent-link's own prompt, another instance's
		// turn, or one whose id could not be recorded.
		"an unrecorded turn with a seat's prompt": {change: func(h home, _ *ThreadEntry) { h.add("dead", "", ourTurn("p", old)) }, want: unsure},
		"a thread of 0.6.88":                      {change: func(_ home, e *ThreadEntry) { e.Turns = nil }, want: unsure},
		"a turn steered with agent-link's words": {change: func(h home, _ *ThreadEntry) {
			h.turns["dead"][0] = turnOfItems("t1", old, userMessage(testPrompt), userMessage(testPrompt+", нет, иначе"))
		}, want: unsure},
		"a person may have steered a child": {change: func(h home, _ *ThreadEntry) {
			h.add("kid2", "dead", childTurn("k3", "t2", old, userMessage("нет, иначе")))
		}, want: unsure},
		"a child got an agent's text twice": {change: func(h home, _ *ThreadEntry) {
			h.add("kid", "dead", childTurn("k3", "t2", old, userMessage("проверь")))
		}, want: unsure},
		"a child got what another was sent": {change: func(h home, _ *ThreadEntry) {
			h.turns["dead"] = append(h.turns["dead"], turnOfItems("t1", old, send("completed", "kid", "ещё")))
			h.add("kid2", "dead", childTurn("k3", "t2", old, userMessage("ещё")))
		}, want: unsure},
		"a child got what an agent failed to send": {change: func(h home, _ *ThreadEntry) {
			h.turns["dead"] = append(h.turns["dead"], turnOfItems("t1", old, send("failed", "kid", "ещё")))
			h.add("kid", "dead", childTurn("k3", "t2", old, userMessage("ещё")))
		}, want: unsure},
		"a child's turn without a root": {change: func(h home, _ *ThreadEntry) { h.turns["kid"][0]["rootTurnId"] = nil }, want: unsure},
		"a tool's output started a turn": {change: func(h home, _ *ThreadEntry) {
			h.turns["dead"][0] = turnOfItems("t1", old, map[string]any{"type": "functionCallOutput"})
		}, want: unsure},
		"no turns": {change: func(h home, _ *ThreadEntry) { h.turns["dead"] = nil }, want: unsure},

		"a turn runs":         {change: func(h home, _ *ThreadEntry) { h.turns["dead"][1]["status"] = "inProgress" }, want: kept, err: "inProgress"},
		"a child's turn runs": {change: func(h home, _ *ThreadEntry) { h.turns["kid"][0]["status"] = "inProgress" }, want: kept, err: "inProgress"},
		"items not shown":     {change: func(h home, _ *ThreadEntry) { h.turns["dead"][1]["itemsView"] = "summary" }, want: kept, err: "summary"},
		"active":              {change: func(h home, _ *ThreadEntry) { h.threads["dead"]["status"] = map[string]any{"type": "active"} }, want: kept, err: "active"},
		"unknown state":       {change: func(h home, _ *ThreadEntry) { h.threads["kid"]["status"] = map[string]any{"type": "new"} }, want: kept, err: `"new"`},
		"a queued prompt":     {change: func(h home, _ *ThreadEntry) { h.queued["dead"], h.archived["dead"] = true, false }, want: kept, err: "queued"},
		"queued in a child":   {change: func(h home, _ *ThreadEntry) { h.queued["kid"], h.archived["kid"] = true, false }, want: kept, err: "queued"},
		"an attached thread":  {change: func(h home, _ *ThreadEntry) { h.attached["dead"] = true }, want: kept, err: "attached"},
		"a stranger below it": {change: func(h home, _ *ThreadEntry) { h.stray = true }, want: kept, err: "not below"},
		"open elsewhere":      {change: func(h home, _ *ThreadEntry) { h.refuse["dead"] = "thread kid already has an active writer" }, want: kept, err: "active writer"},

		"forked":                    {change: func(h home, _ *ThreadEntry) { h.refuse["dead"] = "forked history still references it" }, want: kept, err: "forked history", delete: true},
		"not archived by us":        {change: func(_ home, e *ThreadEntry) { e.Archived = time.Time{} }, want: kept, err: "did not archive it", delete: true},
		"needed again":              {needed: true, want: kept, delete: true},
		"codex without delete":      {change: func(h home, _ *ThreadEntry) { h.unknown = "thread/delete" }, want: kept, err: ErrCodexOld.Error(), delete: true},
		"codex without queries":     {change: func(h home, _ *ThreadEntry) { h.unknown = "thread/turns/list" }, want: kept, err: ErrCodexOld.Error(), delete: true},
		"brought back":              {change: func(h home, _ *ThreadEntry) { h.archived["dead"] = false }, want: theirs, delete: true},
		"a child brought back":      {change: func(h home, _ *ThreadEntry) { h.archived["kid"] = false }, want: theirs, delete: true},
		"touched since its archive": {change: func(h home, _ *ThreadEntry) { h.threads["kid"]["updatedAt"] = now.Unix() }, want: theirs, delete: true},

		// A person at work between the look at the thread's turns and the request.
		"a turn meanwhile": {change: func(h home, _ *ThreadEntry) {
			while(h, func() {
				h.archived["dead"], h.threads["dead"]["updatedAt"] = false, now.Unix()
				h.add("dead", "", personTurn("p", now.Unix()))
			})
		}, want: kept, err: "changed", delete: true},
		"a turn meanwhile, archived again": {change: func(h home, _ *ThreadEntry) {
			while(h, func() {
				h.turns["dead"] = append(h.turns["dead"], personTurn("p", now.Unix()))
				h.threads["dead"]["updatedAt"] = now.Unix()
			})
		}, want: kept, err: "changed", delete: true},
		"a recent use meanwhile": {change: func(h home, _ *ThreadEntry) {
			while(h, func() { h.threads["kid"]["recencyAt"] = now.Unix() })
		}, want: kept, err: "changed", delete: true},
		"opened meanwhile": {change: func(h home, _ *ThreadEntry) {
			while(h, func() { h.threads["grandkid"]["status"] = map[string]any{"type": "active"} })
		}, want: kept, err: "active", delete: true},
		"a new child meanwhile": {change: func(h home, _ *ThreadEntry) {
			while(h, func() { h.add("kid3", "dead"); h.archived["kid3"] = true })
		}, want: kept, err: "changed", delete: true},
	} {
		run := func(t *testing.T, archived bool, do func(ctx context.Context, r io.Reader, w io.Writer, rec *ThreadRecord) (bool, error)) (*codexHome, ThreadEntry, *ThreadRecord, bool, error) {
			h, e := base(archived)
			if c.change != nil {
				c.change(h, &e)
			}
			rec := openRecord(t, filepath.Join(t.TempDir(), "r.json"))
			rec.f.Threads["dead"] = e
			var done bool
			err := h.serve(t, func(ctx context.Context, r io.Reader, w io.Writer) (err error) {
				done, err = do(ctx, r, w, rec)
				return err
			})
			return h, e, rec, done, err
		}
		left := func(t *testing.T, rec *ThreadRecord) {
			t.Helper()
			rec.setSeated("dead") // a seat still has it
			rec.addTurn("dead", "t9")
			rec.Drop("dead")
			rec.setSeated("dead")
			if got := recorded(t, openRecord(t, rec.path)); len(got) != 0 {
				t.Fatalf("a person's thread came back: %v", got)
			}
		}
		t.Run("delete/"+name, func(t *testing.T) {
			h, e, rec, gone, err := run(t, true, func(ctx context.Context, r io.Reader, w io.Writer, rec *ThreadRecord) (bool, error) {
				return CodexDelete(ctx, r, w, "1.0", "dead", rec, func() bool { return !c.needed })
			})
			_, there := h.threads["dead"]
			if want := c.want == deleted; gone != want || there == want || h.threads["neighbour"] == nil {
				t.Fatalf("gone %v, there %v, err %v, requests %v", gone, there, err, h.changes)
			}
			if c.err != "forked history" && c.err != "active writer" && c.want != deleted && len(h.changes) != 0 {
				t.Fatalf("requests %v", h.changes)
			}
			switch now := rec.f.Threads["dead"]; c.want {
			case theirs:
				if !errors.Is(err, errForeignTurn) {
					t.Fatalf("err %v", err)
				}
				left(t, rec)
			case unsure:
				if !errors.Is(err, errUnsure) || !now.Keep || !now.Archived.Equal(e.Archived) {
					t.Fatalf("err %v, recorded %+v", err, now)
				}
			case kept:
				if (err == nil) != (c.err == "") || err != nil && !strings.Contains(err.Error(), c.err) || !reflect.DeepEqual(now, e) {
					t.Fatalf("err %v, recorded %+v", err, now)
				}
			}
		})
		if c.delete {
			continue
		}
		t.Run("archive/"+name, func(t *testing.T) {
			h, e, rec, _, err := run(t, false, func(ctx context.Context, r io.Reader, w io.Writer, rec *ThreadRecord) (bool, error) {
				return false, CodexArchive(ctx, r, w, "1.0", []string{"dead"}, rec, anyClaim)
			})
			now := rec.f.Threads["dead"]
			switch c.want {
			case theirs:
				if err != nil || h.archived["dead"] {
					t.Fatalf("err %v, requests %v", err, h.changes)
				}
				left(t, rec)
			case kept:
				if err == nil || !strings.Contains(err.Error(), c.err) || h.archived["dead"] || !reflect.DeepEqual(now, e) {
					t.Fatalf("err %v, requests %v, recorded %+v", err, h.changes, now)
				}
			default:
				if err != nil || !h.archived["dead"] || time.Since(now.Archived).Abs() > time.Minute || now.Keep != (c.want == unsure) {
					t.Fatalf("err %v, requests %v, recorded %+v", err, h.changes, now)
				}
			}
		})
	}
}

// Without a record, or off it, nothing is archived or deleted; a thread that is
// archived already is not noted as agent-link's archival; an old Codex, which
// cannot tell, still archives.
func TestCodexArchiveRecord(t *testing.T) {
	h := &codexHome{}
	h.add("other", "", ourTurn("t1", 1))
	archive := func(rec *ThreadRecord) error {
		return h.serve(t, func(ctx context.Context, r io.Reader, w io.Writer) error {
			return CodexArchive(ctx, r, w, "1.0", []string{"other"}, rec, anyClaim)
		})
	}
	good := openRecord(t, filepath.Join(t.TempDir(), "r.json"))
	for _, rec := range []*ThreadRecord{nil, good, openRecord(t, t.TempDir())} {
		err := h.serve(t, func(ctx context.Context, r io.Reader, w io.Writer) error {
			_, err := CodexDelete(ctx, r, w, "1.0", "other", rec, func() bool { return true })
			return err
		})
		if aerr := archive(rec); err == nil || errors.Is(err, errForeignTurn) || aerr == nil || len(h.changes) != 0 {
			t.Fatalf("delete: %v, archive: %v, requests %v", err, aerr, h.changes)
		}
	}
	good.addTurn("other", "t1")
	h.archived["other"] = true
	if err := archive(good); err != nil || len(h.changes) != 0 || !good.f.Threads["other"].Archived.IsZero() {
		t.Fatalf("%v, requests %v, recorded %+v", err, h.changes, good.f.Threads)
	}
	back := openRecord(t, filepath.Join(t.TempDir(), "back.json"))
	back.addTurn("other", "t1")
	back.SetArchived(time.Now(), "other")
	h.archived["other"] = false
	if err := archive(back); err != nil || len(h.changes) != 0 || !back.f.Threads["other"].Theirs {
		t.Fatalf("brought back: %v, requests %v, recorded %+v", err, h.changes, back.f.Threads)
	}
	h.unknown = "thread/queue/list"
	if err := archive(good); err != nil || len(h.changes) != 1 || good.f.Threads["other"].Archived.IsZero() {
		t.Fatalf("%v, requests %v, recorded %+v", err, h.changes, good.f.Threads)
	}
}
