//go:build seatse2e

package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// fakeModel answers Codex as a model provider: "ok" to every prompt, after a
// subagent for one that says SPAWN.
func fakeModel(w http.ResponseWriter, r *http.Request) {
	var q struct {
		Input []json.RawMessage `json:"input"`
	}
	b, _ := io.ReadAll(r.Body)
	if !strings.HasSuffix(r.URL.Path, "/responses") || json.Unmarshal(b, &q) != nil || len(q.Input) == 0 {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	id := randomHex(6)
	item := map[string]any{"type": "message", "role": "assistant", "id": "m" + id, "content": []any{map[string]any{"type": "output_text", "text": "ok"}}}
	if strings.Contains(string(q.Input[len(q.Input)-1]), "SPAWN") {
		item = map[string]any{"type": "function_call", "id": "f" + id, "call_id": "c" + id, "namespace": "multi_agent_v1", "name": "spawn_agent", "arguments": `{"message":"child task"}`}
	}
	w.Header().Set("Content-Type", "text/event-stream")
	for _, ev := range []map[string]any{
		{"type": "response.created", "response": map[string]any{"id": id}},
		{"type": "response.output_item.done", "item": item},
		{"type": "response.completed", "response": map[string]any{"id": id, "usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2}}},
	} {
		j, _ := json.Marshal(ev)
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev["type"], j)
	}
}

// TestCodexDeleteE2E deletes a seat's thread and its subagent's with the real
// Codex on PATH, in a CODEX_HOME of its own and with a fake model: no login, no
// quota. A person's turn, in the thread or in the subagent's, an unarchive and a
// fork keep it.
//
//	go test -tags seatse2e -run TestCodexDeleteE2E -v ./internal/node
func TestCodexDeleteE2E(t *testing.T) {
	model := httptest.NewServer(http.HandlerFunc(fakeModel))
	defer model.Close()
	home, dir := t.TempDir(), t.TempDir()
	t.Setenv("CODEX_HOME", home)
	t.Setenv("CODEX_SQLITE_HOME", home)
	config := "model = \"gpt-5.5\"\nmodel_provider = \"fake\"\n[model_providers.fake]\nname = \"fake\"\nbase_url = \"" + model.URL + "/v1\"\nwire_api = \"responses\"\n"
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	rec := openRecord(t, filepath.Join(t.TempDir(), "r.json"))
	l := DesktopLauncher{Version: "e2e", Threads: rec}
	// seat runs two turns of a seat, as a node does: codex exec opens the thread,
	// app-server resumes it.
	seat := func() string {
		t.Helper()
		id := ""
		for _, prompt := range []string{SeatIntroPrefix + "Codex»", "agent-link: новые сообщения (1). SPAWN"} {
			spec := LaunchSpec{Provider: ProviderCodex, Folder: dir, Seat: "seat-1", NoOpen: true, ResumeID: id, Prompt: prompt, Turn: rec.addTurn}
			if err := l.Run(t.Context(), spec, func(sid string) { id = sid }); err != nil {
				t.Fatal(err)
			}
		}
		if e := rec.f.Threads[id]; len(e.Turns) != 2 {
			t.Fatalf("recorded %+v", e)
		}
		return id
	}
	codex := func(fn func(c *codexConn) error) {
		t.Helper()
		if err := l.codexServer(t.Context(), func(ctx context.Context, r io.Reader, w io.Writer) error {
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			c := newCodexConn(ctx, r, w)
			return errors.Join(c.initialize("e2e", true), fn(c))
		}); err != nil {
			t.Fatal(err)
		}
	}
	child := func(id string) (kid string) {
		t.Helper()
		codex(func(c *codexConn) error {
			kids, err := c.threadsBy(false, "ancestorThreadId", id)
			if err == nil && len(kids) != 1 {
				err = fmt.Errorf("children %+v", kids)
			}
			if err == nil {
				kid = kids[0].ID
			}
			return err
		})
		return kid
	}
	person := func(id string) string {
		t.Helper()
		codex(func(c *codexConn) error {
			var th struct {
				Thread codexThread `json:"thread"`
			}
			method, params := "thread/start", map[string]any{"cwd": dir}
			if id != "" {
				method, params = "thread/resume", map[string]any{"threadId": id}
			}
			var turn any
			err := c.call(method, params, &th)
			id = th.Thread.ID
			if err == nil {
				err = c.call("turn/start", map[string]any{"threadId": id, "input": []any{map[string]any{"type": "text", "text": "почини"}}}, &turn)
			}
			for err == nil {
				var m rpcMsg
				if m, err = c.notification(); m.Method == "turn/completed" {
					break
				}
			}
			return err
		})
		return id
	}
	there := func(id string) (ok bool) {
		t.Helper()
		codex(func(c *codexConn) error {
			var th any
			ok = c.call("thread/read", map[string]any{"threadId": id}, &th) == nil
			return nil
		})
		return ok
	}
	del := func(id string) (bool, error) {
		return l.DeleteSession(t.Context(), id, func() bool { return true })
	}
	archive := func(id string) {
		t.Helper()
		if err := l.ArchiveSessions(t.Context(), ProviderCodex, []string{id}, anyClaim); err != nil {
			t.Fatal(err)
		}
		if rec.f.Threads[id].Archived.IsZero() {
			t.Fatalf("%s is not archived", id)
		}
	}
	unarchive := func(id string) {
		t.Helper()
		if err := l.UnarchiveSession(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}

	neighbour, dead := person(""), seat()
	kid := child(dead)
	if gone, err := del(dead); gone || err == nil {
		t.Fatalf("deleted a thread that is not archived: %v %v", gone, err)
	}
	archive(dead)

	// A person used them before the archival: they are not even archived.
	used, usedKid := seat(), seat()
	person(used)
	person(child(usedKid))
	if err := l.ArchiveSessions(t.Context(), ProviderCodex, []string{used, usedKid}, anyClaim); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{used, usedKid} {
		if !rec.f.Threads[id].Theirs || !there(id) || !there(child(id)) {
			t.Fatalf("%s: %+v", id, rec.f.Threads[id])
		}
	}
	// Or after it: they brought one back, or forked it, or used it while it was
	// checked and archived it again.
	back, forked, meanwhile := seat(), seat(), seat()
	codex(func(c *codexConn) error {
		var th any
		return c.call("thread/fork", map[string]any{"threadId": forked}, &th)
	})
	for _, id := range []string{back, forked, meanwhile} {
		archive(id)
	}
	unarchive(back)
	for id, want := range map[string]string{back: errForeignTurn.Error(), forked: "forked history"} {
		if gone, err := del(id); gone || err == nil || !strings.Contains(err.Error(), want) || !there(id) {
			t.Fatalf("%s: gone %v, %v, want %s", id, gone, err, want)
		}
	}
	codex(func(c *codexConn) error {
		before, err := c.tree(meanwhile)
		if err != nil {
			return err
		}
		unarchive(meanwhile)
		person(meanwhile)
		var none any
		if err := l.codexServer(t.Context(), func(ctx context.Context, r io.Reader, w io.Writer) error {
			c := newCodexConn(ctx, r, w)
			return errors.Join(c.initialize("e2e", true), c.call("thread/archive", map[string]any{"threadId": meanwhile}, &none))
		}); err != nil {
			return err
		}
		after, err := c.tree(meanwhile)
		if err == nil && reflect.DeepEqual(before, after) {
			err = errors.New("a turn of a person changes nothing in the tree")
		}
		t.Logf("before %+v\nafter %+v", before, after)
		return err
	})
	if gone, err := del(dead); !gone || err != nil {
		t.Fatalf("the dead thread stays: %v", err)
	}
	if there(dead) || there(kid) || !there(neighbour) || !there(used) {
		t.Fatalf("dead %v, its child %v, neighbour %v, used %v", there(dead), there(kid), there(neighbour), there(used))
	}
	if gone, err := del(dead); !gone || err != nil {
		t.Fatalf("a thread that is gone: %v %v", gone, err)
	}
}
