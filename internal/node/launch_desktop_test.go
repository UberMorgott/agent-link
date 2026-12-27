package node

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeDirect is a DirectLauncher: Run gets session started (none when
// empty), runs during (the turn) and returns err.
type fakeDirect struct {
	fakeLauncher
	direct  bool
	session string
	err     error
	during  func()
	runs    []LaunchSpec
	runMu   sync.Mutex
}

func (l *fakeDirect) Direct(string) bool { return l.direct }

func (l *fakeDirect) Run(_ context.Context, spec LaunchSpec, started func(string)) error {
	l.runMu.Lock()
	l.runs = append(l.runs, spec)
	l.runMu.Unlock()
	if l.session != "" {
		started(l.session)
	}
	if l.during != nil {
		l.during()
	}
	return l.err
}

func (l *fakeDirect) allRuns() []LaunchSpec {
	l.runMu.Lock()
	defer l.runMu.Unlock()
	return slices.Clone(l.runs)
}

func TestClaudeArgsAndDeepLink(t *testing.T) {
	if got := strings.Join(ClaudeArgs(LaunchSpec{Prompt: "x y"}), " "); got != "-p --output-format stream-json --verbose --permission-mode bypassPermissions" {
		t.Errorf("new: %q", got)
	}
	if got := strings.Join(ClaudeArgs(LaunchSpec{ResumeID: "abc"}), " "); got != "-p --output-format stream-json --verbose --permission-mode bypassPermissions --resume abc" {
		t.Errorf("resume: %q", got)
	}
	if got := DeepLink(ProviderClaude, "a-1"); got != "claude://resume?session=a-1" {
		t.Errorf("claude link %q", got)
	}
	if got := DeepLink(ProviderCodex, "t-1"); got != "codex://threads/t-1" {
		t.Errorf("codex link %q", got)
	}
}

func TestReadClaudeStream(t *testing.T) {
	var got []string
	started := func(id string) { got = append(got, id) }
	in := `{"type":"system","subtype":"init","session_id":"s-1"}` + "\n" + `not json` + "\n" +
		`{"type":"assistant","session_id":"s-1"}` + "\n" + `{"type":"result","subtype":"success","is_error":false,"session_id":"s-1"}` + "\n"
	id, err := ReadClaudeStream(strings.NewReader(in), started)
	if err != nil || id != "s-1" || !slices.Equal(got, []string{"s-1"}) {
		t.Fatalf("ok: %q %v %v", id, err, got)
	}
	// The init event's model is what the turn runs with (no effort in it).
	var ran []string
	in = `{"type":"system","subtype":"hook_started","session_id":"s-3"}` + "\n" +
		`{"type":"system","subtype":"init","session_id":"s-3","model":"claude-opus-5-5[1m]"}` + "\n" + `{"type":"result","subtype":"success","session_id":"s-3"}` + "\n"
	if _, err := readClaudeStream(strings.NewReader(in), func(string) {}, nil, func(m, e string) { ran = append(ran, m+"/"+e) }, nil); err != nil ||
		!slices.Equal(ran, []string{"claude-opus-5-5[1m]/"}) {
		t.Fatalf("model: %v %v", err, ran)
	}
	got = nil
	in = `{"type":"system","subtype":"init","session_id":"s-2"}` + "\n" + `{"type":"result","subtype":"error_during_execution","is_error":true,"result":"boom"}` + "\n"
	if id, err := ReadClaudeStream(strings.NewReader(in), started); id != "s-2" || err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("error: %q %v", id, err)
	}
	if id, err := ReadClaudeStream(strings.NewReader("Error: not logged in\n"), started); id != "" || err == nil {
		t.Fatalf("no session: %q %v", id, err)
	}
}

// fakeAppServer answers CodexTurn like codex app-server: it records the
// requests, asks one approval mid-turn and completes the turn with status;
// with early, it completes the turn before it answers turn/start.
func fakeAppServer(t *testing.T, r io.Reader, w io.Writer, status string, early bool, wantPrompt string, seen *[]string) {
	t.Helper()
	sc := bufio.NewScanner(r)
	enc := json.NewEncoder(w)
	archived := true // thread "arch", until unarchived
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Errorf("bad json %q", sc.Text())
			return
		}
		method, _ := m["method"].(string)
		params, _ := m["params"].(map[string]any)
		if method == "" { // our answer to the approval request
			res, _ := m["result"].(map[string]any)
			decision, _ := res["decision"].(string)
			*seen = append(*seen, "reply:"+decision)
			_ = enc.Encode(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": "th-x",
				"turn": map[string]any{"id": "other", "status": "completed"}}}) // another turn: ignored
			_ = enc.Encode(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": "th-1",
				"turn": map[string]any{"id": "tu-1", "status": status, "error": map[string]any{"message": "quota"}}}})
			continue
		}
		*seen = append(*seen, method)
		id := m["id"]
		switch method {
		case "initialize":
			_ = enc.Encode(map[string]any{"id": id, "result": map[string]any{"userAgent": "x"}})
		case "thread/start":
			if params["cwd"] != `C:\p` || params["approvalPolicy"] != "never" || params["sandbox"] != "danger-full-access" {
				t.Errorf("thread/start %v", params)
			}
			_ = enc.Encode(map[string]any{"id": id, "result": map[string]any{"thread": map[string]any{"id": "th-1"},
				"model": "gpt-6.1-sol", "reasoningEffort": "medium"}})
		case "thread/resume":
			if params["threadId"] == "busy" {
				_ = enc.Encode(map[string]any{"id": id, "error": map[string]any{"code": -32600, "message": "already has an active writer"}})
				continue
			}
			if params["threadId"] == "arch" && archived {
				_ = enc.Encode(map[string]any{"id": id, "error": map[string]any{"code": -32600, "message": "session arch is archived"}})
				continue
			}
			if params["threadId"] != "th-1" && params["threadId"] != "arch" {
				t.Errorf("resume %v", params)
			}
			_ = enc.Encode(map[string]any{"id": id, "result": map[string]any{"thread": map[string]any{"id": "th-1"},
				"model": "gpt-6.1-sol", "reasoningEffort": nil}})
		case "thread/unarchive":
			if params["threadId"] != "arch" || !archived {
				_ = enc.Encode(map[string]any{"id": id, "error": map[string]any{"code": -32600, "message": "no archived rollout found"}})
				continue
			}
			archived = false
			_ = enc.Encode(map[string]any{"id": id, "result": map[string]any{"thread": map[string]any{"id": "arch"}}})
		case "turn/start":
			input, _ := params["input"].([]any)
			var in map[string]any
			if len(input) == 1 {
				in, _ = input[0].(map[string]any)
			}
			sandbox, _ := params["sandboxPolicy"].(map[string]any)
			if params["threadId"] != "th-1" || in["type"] != "text" || in["text"] != wantPrompt ||
				params["approvalPolicy"] != "never" || sandbox["type"] != "dangerFullAccess" {
				t.Errorf("turn/start %v", params)
			}
			_ = enc.Encode(map[string]any{"method": "turn/started", "params": map[string]any{"threadId": "th-1",
				"turn": map[string]any{"id": "tu-1"}}})
			if early { // a fast turn: done before its answer
				_ = enc.Encode(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": "th-1",
					"turn": map[string]any{"id": "tu-1", "status": status}}})
				_ = enc.Encode(map[string]any{"id": id, "result": map[string]any{"turn": map[string]any{"id": "tu-1", "status": "inProgress"}}})
				continue
			}
			_ = enc.Encode(map[string]any{"id": id, "result": map[string]any{"turn": map[string]any{"id": "tu-1", "status": "inProgress"}}})
			_ = enc.Encode(map[string]any{"id": 99, "method": "item/commandExecution/requestApproval", "params": map[string]any{}})
		}
	}
}

func TestReadCodexSeat(t *testing.T) {
	const start = `{"type":"thread.started","thread_id":"exec-1"}
{"type":"turn.started"}
`
	for _, c := range []struct {
		name, stream, answer string
		wantStart, wantError bool
	}{
		{"complete", start + `{"type":"item.started","item":{"type":"mcp_tool_call","server":"agentlink","tool":"discuss"}}
{"type":"item.completed","item":{"type":"agent_message","text":"working"}}
{"type":"item.completed","item":{"type":"agent_message","text":"done"}}
{"type":"turn.completed"}`, "done", true, false},
		{"failed", start + `{"type":"turn.failed","error":{"message":"quota"}}`, "", true, true},
		{"unstarted", `{"type":"thread.started","thread_id":"exec-1"}
{"type":"turn.completed"}`, "", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			var started, answer string
			var states []string
			spec := LaunchSpec{Answer: func(value string) { answer = value },
				Doing: func(kind string, _ int) { states = append(states, kind) }}
			id, err := readCodexSeat(strings.NewReader(c.stream), spec, func(id string) { started = id })
			if id != "exec-1" || (started == id) != c.wantStart || (err != nil) != c.wantError || answer != c.answer {
				t.Fatalf("id %q, started %q, err %v, answer %q", id, started, err, answer)
			}
			if !c.wantError && !slices.Equal(states, []string{AgentWaiting, AgentThinking}) {
				t.Fatalf("states %v", states)
			}
		})
	}
}

func TestReportCodexSeatTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollout.jsonl")
	err := os.WriteFile(path, []byte(`{"type":"session_meta","payload":{"model_provider":"openai"}}
{"type":"turn_context","payload":{"turn_id":"t-1","model":"gpt-5.4","effort":"low"}}
`), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	var got string
	found := reportCodexSeatTurn(path, func(turn, model, effort string) { got = turn + "/" + model + "/" + effort })
	if !found || got != "t-1/gpt-5.4/low" {
		t.Fatalf("reported %q", got)
	}
}

// The turn of a new session is reported also when its rollout comes, or can be
// read whole, only a moment after codex exec ended.
func TestCodexSeatTurnComesLate(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, "sessions", "2026", "01", "02")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(150*time.Millisecond, func() {
		_ = os.WriteFile(filepath.Join(dir, "rollout-x-late.jsonl"), []byte(`{"type":"turn_context","payload":{"turn_id":"t-1","model":"m"}}`+"\n"), 0o600)
	})
	var got []string
	awaitCodexSeatTurn(home, "late", func(turn, _, _ string) { got = append(got, turn) })
	if !slices.Equal(got, []string{"t-1"}) {
		t.Fatalf("reported %v", got)
	}
}

func TestCodexTurn(t *testing.T) {
	const prompt = "line1\n\"q\""
	const intro = SeatIntroPrefix + "Codex»"
	for _, c := range []struct {
		resume, status string
		early, wantErr bool
		seat, noOpen   bool
	}{
		{status: "completed"},
		{status: "completed", seat: true},
		{resume: "th-1", status: "completed", seat: true, noOpen: true},
		{resume: "busy", status: "completed", seat: true},
		{resume: "busy", status: "completed", seat: true, noOpen: true},
		{resume: "arch", status: "completed"},
		{status: "failed", wantErr: true},
		{status: "interrupted", wantErr: true},
		{status: "completed", early: true},
		{status: "interrupted", early: true, wantErr: true},
	} {
		sr, cw := io.Pipe() // client -> server
		cr, sw := io.Pipe() // server -> client
		var seen []string
		done := make(chan struct{})
		spec := LaunchSpec{Provider: ProviderCodex, Folder: `C:\p`, ResumeID: c.resume, Prompt: prompt, NoOpen: c.noOpen}
		if c.seat {
			spec.Seat = "seat-1"
			if c.resume != "" {
				spec.SeatIntro = intro
			}
		}
		wantPrompt := prompt
		if c.resume == "busy" {
			wantPrompt = intro + "\n\n" + prompt
		}
		go func() {
			defer close(done)
			fakeAppServer(t, sr, sw, c.status, c.early, wantPrompt, &seen)
			_ = sw.Close()
		}()
		var started, ran []string
		var logs strings.Builder
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		spec.Ran = func(model, effort string) { ran = append(ran, model+"/"+effort) }
		spec.Log = slog.New(slog.NewTextHandler(&logs, nil))
		id, err := CodexTurn(ctx, cr, cw, spec, "1.0", func(s string) { started = append(started, s) })
		cancel()
		_ = cw.Close()
		<-done
		if c.resume == "busy" && c.noOpen {
			want := []string{"initialize", "initialized", "thread/resume", "thread/unarchive"}
			if !errors.Is(err, errCodexSeatNeedsThread) || id != "" || len(started) != 0 || !slices.Equal(seen, want) {
				t.Fatalf("background replacement: id %q, err %v, started %v, requests %v", id, err, started, seen)
			}
			continue
		}
		if id != "th-1" || (err != nil) != c.wantErr || !slices.Equal(started, []string{"th-1"}) {
			t.Fatalf("%+v: id %q err %v started %v", c, id, err, started)
		}
		// The thread's model and effort, once (a resumed thread: the model's default effort).
		wantRan := "gpt-6.1-sol/medium"
		if c.resume == "th-1" || c.resume == "arch" {
			wantRan = "gpt-6.1-sol/"
		}
		// A refused resume is logged with its reason before the new thread;
		// an archived thread is unarchived and resumed instead.
		failed := strings.Contains(logs.String(), "thread/resume failed")
		if failed != (c.resume == "busy") || (c.resume == "busy" && !strings.Contains(logs.String(), "active writer")) ||
			(c.resume == "arch") != strings.Contains(logs.String(), "unarchived") {
			t.Fatalf("%+v: logs %s", c, logs.String())
		}
		if !slices.Equal(ran, []string{wantRan}) {
			t.Fatalf("%+v: ran %v", c, ran)
		}
		if c.status == "interrupted" && !errors.Is(err, ErrTurnInterrupted) {
			t.Fatalf("%+v: interrupted: %v", c, err)
		}
		want := []string{"initialize", "initialized", "thread/start", "turn/start", "reply:decline"}
		if c.early {
			want = want[:4]
		}
		switch c.resume {
		case "th-1":
			want[2] = "thread/resume"
		case "busy": // refused, not archived: a new thread
			want = slices.Insert(want, 2, "thread/resume", "thread/unarchive")
		case "arch": // archived: unarchived and resumed
			want = slices.Replace(want, 2, 3, "thread/resume", "thread/unarchive", "thread/resume")
		}
		if !slices.Equal(seen, want) {
			t.Fatalf("%+v: requests %v", c, seen)
		}
	}
	// An error answer ends it before any turn.
	sr, cw := io.Pipe()
	cr, sw := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		sc := bufio.NewScanner(sr)
		sc.Scan()
		_, _ = sw.Write([]byte(`{"id":1,"error":{"code":-1,"message":"nope"}}` + "\n"))
		_, _ = io.Copy(io.Discard, sr)
		_ = sw.Close()
	}()
	_, err := CodexTurn(context.Background(), cr, cw, LaunchSpec{Folder: `C:\p`}, "", func(string) { t.Error("started") })
	if err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("error answer: %v", err)
	}
	_ = cw.Close()
	<-done

	// A turn/start response means the prompt may already be running, so the
	// session is reported and must not fall back; without turn/started its
	// completion still cannot count as success.
	sr, cw = io.Pipe()
	cr, sw = io.Pipe()
	done = make(chan struct{})
	go func() {
		defer close(done)
		sc := bufio.NewScanner(sr)
		enc := json.NewEncoder(sw)
		for sc.Scan() {
			var m map[string]any
			_ = json.Unmarshal(sc.Bytes(), &m)
			switch m["method"] {
			case "initialize":
				_ = enc.Encode(map[string]any{"id": m["id"], "result": map[string]any{}})
			case "thread/start":
				_ = enc.Encode(map[string]any{"id": m["id"], "result": map[string]any{"thread": map[string]any{"id": "th-1"}}})
			case "turn/start":
				_ = enc.Encode(map[string]any{"id": m["id"], "result": map[string]any{"turn": map[string]any{"id": "tu-1"}}})
				_ = enc.Encode(map[string]any{"method": "turn/started", "params": map[string]any{"threadId": "th-1",
					"turn": map[string]any{"id": ""}}})
				_ = enc.Encode(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": "th-1",
					"turn": map[string]any{"id": "tu-1", "status": "completed"}}})
			}
		}
		_ = sw.Close()
	}()
	var unprovenStarted []string
	_, err = CodexTurn(context.Background(), cr, cw, LaunchSpec{Folder: `C:\p`}, "", func(s string) { unprovenStarted = append(unprovenStarted, s) })
	if err == nil || !strings.Contains(err.Error(), "without turn/started") || !slices.Equal(unprovenStarted, []string{"th-1"}) {
		t.Fatalf("missing turn/started: err %v started %v", err, unprovenStarted)
	}
	_ = cw.Close()
	<-done
}

// anyClaim gives every thread but "taken".
func anyClaim(id string) (func(), bool) { return func() {}, id != "taken" }

// Bringing a thread back is no failure when it is not archived.
func TestCodexUnarchive(t *testing.T) {
	for _, id := range []string{"arch", "th-1"} {
		sr, cw := io.Pipe()
		cr, sw := io.Pipe()
		var seen []string
		done := make(chan struct{})
		go func() {
			defer close(done)
			fakeAppServer(t, sr, sw, "completed", false, "", &seen)
			_ = sw.Close()
		}()
		err := CodexUnarchive(t.Context(), cr, cw, "1.0", id)
		_ = cw.Close()
		<-done
		if err != nil || !slices.Equal(seen, []string{"initialize", "initialized", "thread/unarchive"}) {
			t.Fatalf("%s: %v, requests %v", id, err, seen)
		}
	}
}

// The orphan sweep archives only threads agent-link opened for seats (the
// seat introduction first), idle long enough and not kept by a live seat; a
// person's own thread is never touched.
func TestCodexArchiveOrphans(t *testing.T) {
	now := time.Now()
	old, fresh := now.Add(-2*time.Hour).Unix(), now.Add(-time.Minute).Unix()
	intro := SeatIntroPrefix + "Codex» (Codex) в разговоре проекта"
	th := func(id, preview string, at int64) map[string]any {
		return map[string]any{"id": id, "preview": preview, "updatedAt": at}
	}
	threads := []map[string]any{
		th("orphan-1", intro, old), th("live-1", intro, old), th("fresh-1", intro, fresh),
		th("mine-1", "please fix agent-link: вы — агент «x»", old),
		th("orphan-2", intro, old), th("bad-arch", intro, old), th("orphan-1", intro, old),
		th("wake-1", "agent-link: новые сообщения (1).", old),
	}
	home := &codexHome{listed: threads, pageSize: 4, refuse: map[string]string{"bad-arch": "no rollout"}}
	rec := openRecord(t, filepath.Join(t.TempDir(), "r.json"))
	for _, id := range []string{"orphan-1", "live-1", "fresh-1", "orphan-2", "bad-arch", "th-1", "taken", "th-2", "used"} {
		home.add(id, "", ourTurn(id+"-t1", old))
		rec.addTurn(id, id+"-t1")
	}
	home.add("used", "", personTurn("p", old))
	var archived []string
	err := home.serve(t, func(ctx context.Context, r io.Reader, w io.Writer) (err error) {
		archived, err = CodexArchiveOrphans(ctx, r, w, "1.0", func(id string) bool { return id == "live-1" }, now.Add(-time.Hour), rec, anyClaim)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "bad-arch") || !slices.Equal(archived, []string{"orphan-1", "orphan-2"}) {
		t.Fatalf("archived %v err %v", archived, err)
	}
	if want := []string{"thread/archive:orphan-1", "thread/archive:orphan-2", "thread/archive:bad-arch"}; !slices.Equal(home.changes, want) {
		t.Fatalf("requests %v", home.changes)
	}

	// CodexArchive archives the threads it is given, but for a person's, which
	// leaves the record; failures are joined.
	home.changes = nil
	err = home.serve(t, func(ctx context.Context, r io.Reader, w io.Writer) error {
		return CodexArchive(ctx, r, w, "1.0", []string{"th-1", "bad-arch", "taken", "used", "th-2"}, rec, anyClaim)
	})
	if err == nil || !strings.Contains(err.Error(), "bad-arch") || strings.Contains(err.Error(), "used") ||
		!slices.Equal(home.changes, []string{"thread/archive:th-1", "thread/archive:bad-arch", "thread/archive:th-2"}) {
		t.Fatalf("archive: %v %v", err, home.changes)
	}
	if got := recorded(t, rec); slices.Contains(got, "used") || !slices.Contains(got, "th-1") {
		t.Fatalf("recorded %v", got)
	}
}

// A desktop launch's first turn runs headless: its session is not registered,
// yet the sweep does not end its running lease as session_gone (#28).
func TestLaunchDirectLeaseNotGone(t *testing.T) {
	l := &fakeDirect{direct: true, session: "sess-h"}
	dir := t.TempDir()
	a, b := deliveryPair(t, dir, nil, l)
	m := ask(t, a, b, "please look")
	l.during = func() {
		a.leaseSweep(time.Now())
		if v, _ := a.leases.get(m.ID); v.State != LeaseRunning || v.Owner != "sess-h" || len(v.Fails) != 0 || v.Reason != "" {
			t.Errorf("lease of the running first turn: %+v", v)
		}
	}
	a.launchDue(context.Background(), time.Now().Add(launchGrace+time.Second))
	a.directWG.Wait()
	waitAttempts(t, b, m, AttemptLaunchRequested, AttemptLaunchConfirmed)
	if v, _ := a.leases.get(m.ID); v.State != LeaseAcked || v.Owner != "sess-h" || v.Attempts != 1 {
		t.Fatalf("lease %+v", v)
	}
	a.deliv.mu.Lock()
	turns := len(a.deliv.turns)
	a.deliv.mu.Unlock()
	if turns != 0 {
		t.Fatalf("first turn still tracked after it ended: %d", turns)
	}
}

// A desktop launch's first turn far longer than a lease keeps its claim and
// lease: nobody else gets its messages.
func TestLongLaunchKeepsLease(t *testing.T) {
	l := &fakeDirect{direct: true, session: "sess-l"}
	dir := t.TempDir()
	a, b := deliveryPair(t, dir, nil, l)
	m := ask(t, a, b, "please look")
	l.during = func() {
		a.sess.claimMu.Lock()
		c := a.sess.claims[m.ID]
		c.at = c.at.Add(-10 * turnLease)
		a.sess.claims[m.ID] = c
		a.sess.claimMu.Unlock()
		now := time.Now()
		for range 10 {
			now = now.Add(turnLease * 2 / 3)
			a.leaseSweep(now)
			a.launchDue(context.Background(), now)
			if v, _ := a.leases.get(m.ID); v.State != LeaseRunning || v.Owner != "sess-l" || !v.Deadline.After(now) || !a.launchHeld()[m.ID] {
				t.Errorf("lease of the running first turn: %+v", v)
			}
		}
	}
	a.launchDue(context.Background(), time.Now().Add(launchGrace+time.Second))
	a.directWG.Wait()
	waitAttempts(t, b, m, AttemptLaunchRequested, AttemptLaunchConfirmed)
	if v, _ := a.leases.get(m.ID); v.State != LeaseAcked || v.Attempts != 1 || len(l.allRuns()) != 1 || len(a.launchHeld()) != 0 {
		t.Fatalf("lease %+v, runs %d, held %v", v, len(l.allRuns()), a.launchHeld())
	}
}

// In desktop mode the node claims the messages, runs the first turn itself
// with them as its prompt and reads them as the opened session's only once
// the turn succeeded; it is the area's last session from then on (its
// provider is the next launch's), but never resumed.
func TestLaunchDirect(t *testing.T) {
	l := &fakeDirect{direct: true, session: "sess-1"}
	dir := t.TempDir()
	a, b := deliveryPair(t, dir, nil, l)
	m := ask(t, a, b, "please look")
	l.during = func() { // the turn runs: not acknowledged yet
		if p, _ := a.Unread("", "", 10); len(p.Messages) != 1 {
			t.Errorf("acknowledged before the turn ended: %+v", p.Messages)
		}
	}
	ctx := context.Background()
	later := time.Now().Add(launchGrace + time.Second)
	a.launchDue(ctx, later)
	a.directWG.Wait()
	runs := l.allRuns()
	if len(runs) != 1 || len(l.all()) != 0 || runs[0].Folder != dir || runs[0].ResumeID != "" ||
		!strings.HasPrefix(runs[0].Prompt, "agent-link: 1 new ") || !strings.Contains(runs[0].Prompt, "please look") ||
		!strings.Contains(runs[0].Prompt, "id "+m.ID) {
		t.Fatalf("runs %+v launches %+v", runs, l.all())
	}
	waitAttempts(t, b, m, AttemptLaunchRequested, AttemptLaunchConfirmed)
	if p, _ := a.Unread("", "", 10); len(p.Messages) != 0 {
		t.Fatalf("still unread: %+v", p.Messages)
	}
	if len(a.launchHeld()) != 0 {
		t.Fatalf("launch claim kept: %v", a.launchHeld())
	}
	// Leased to the launch, running once its session was named, acked by it.
	if l, _ := a.leases.get(m.ID); l.State != LeaseAcked || l.Owner != "sess-1" || l.Via != ViaLaunch || l.Attempts != 1 {
		t.Fatalf("lease %+v", l)
	}
	a.sess.mu.Lock()
	ls := a.sess.recent[""]
	a.sess.mu.Unlock()
	if ls.SessionID != "sess-1" || ls.Provider != ProviderClaude || ls.Folder != dir {
		t.Fatalf("last session %+v", ls)
	}
	l.during = nil
	// The next one is a new session again, never a resume (nothing proves
	// the last one is closed).
	ask(t, a, b, "more")
	a.launchDue(ctx, later.Add(launchDebounce+launchGrace+time.Minute))
	a.directWG.Wait()
	if runs := l.allRuns(); len(runs) != 2 || runs[1].ResumeID != "" {
		t.Fatalf("resumed %+v", runs)
	}
}

// While the first turn runs, the launch holds the messages: a session that
// registers meanwhile neither sees nor claims them (no double delivery).
func TestLaunchDirectHoldsClaim(t *testing.T) {
	l := &fakeDirect{direct: true, session: "sess-1"}
	dir := t.TempDir()
	a, b := deliveryPair(t, dir, nil, l)
	m := ask(t, a, b, "only once")
	l.during = func() {
		if _, err := a.RegisterSession(SessionRequest{SessionID: "s-other", Provider: "claude", Folder: dir}); err != nil {
			t.Error(err)
			return
		}
		if p, _ := a.UnreadFor(dir, "s-other", "", 10); len(p.Messages) != 0 {
			t.Errorf("hooks see the launch's message: %+v", p.Messages)
		}
		if got, _ := a.Claim(ClaimRequest{IDs: []string{m.ID}, SessionID: "s-other"}); len(got) != 0 {
			t.Errorf("claimed the launch's message: %v", got)
		}
		var um UnreadMessage
		um.Message = m
		if msgs := a.launchClaim("", []UnreadMessage{um}, nil, time.Now()); len(msgs) != 0 {
			t.Errorf("claimed twice: %v", msgs)
		}
	}
	a.launchDue(context.Background(), time.Now().Add(launchGrace+time.Second))
	a.directWG.Wait()
	waitAttempts(t, b, m, AttemptLaunchRequested, AttemptLaunchConfirmed)
	res, _ := a.Ack("", AckRequest{IDs: []string{m.ID}})
	if len(res) != 1 || res[0].WasUnread || res[0].Assigned != "session:sess-1" {
		t.Fatalf("not the opened session's: %+v", res)
	}
}

// A desktop launch that never starts is launch_failed, leaves the message
// unread and not spent, and opens Terminal once instead; launch mode
// terminal, or no desktop app, opens Terminal directly.
func TestLaunchDirectFallback(t *testing.T) {
	l := &fakeDirect{direct: true, err: errors.New("spawn failed")}
	dir := t.TempDir()
	a, b := deliveryPair(t, dir, nil, l)
	m := ask(t, a, b, "hello")
	ctx := context.Background()
	t0 := time.Now().Add(launchGrace + time.Second)
	a.launchDue(ctx, t0)
	a.directWG.Wait()
	waitAttempts(t, b, m, AttemptLaunchRequested, AttemptLaunchFailed+":start_error")
	if p, _ := a.Unread("", "", 10); len(p.Messages) != 1 {
		t.Fatalf("unread %+v", p.Messages)
	}
	if got := l.all(); len(got) != 1 || got[0].ResumeID != "" || got[0].Folder != dir {
		t.Fatalf("terminal fallback %+v", got)
	}
	a.deliv.mu.Lock()
	spent, fallback := a.deliv.isSpent(m.ID), a.deliv.pending[""]
	clear(a.deliv.pending) // the fallback is not awaited
	a.deliv.mu.Unlock()
	if spent || fallback == nil || fallback.direct {
		t.Fatalf("spent %v pending %+v", spent, fallback)
	}

	a.SetLaunchMode(LaunchTerminal)
	ask(t, a, b, "via terminal")
	t1 := t0.Add(launchDebounce + launchGrace + time.Minute)
	a.launchDue(ctx, t1)
	if len(l.all()) != 2 || len(l.allRuns()) != 1 {
		t.Fatalf("terminal mode: launches %d runs %d", len(l.all()), len(l.allRuns()))
	}

	a.SetLaunchMode(LaunchDesktop)
	l.direct = false // no desktop app
	a.deliv.mu.Lock()
	clear(a.deliv.pending)
	a.deliv.mu.Unlock()
	ask(t, a, b, "no app")
	a.launchDue(ctx, t1.Add(launchDebounce+launchGrace+time.Minute))
	if len(l.all()) != 3 || len(l.allRuns()) != 1 {
		t.Fatalf("no desktop app: launches %d runs %d", len(l.all()), len(l.allRuns()))
	}
}

// A first turn that started but failed or timed out proves nothing: the
// messages stay unread, the claim is dropped (a session's hooks may take
// them), launch_failed:<reason> and needs_human; neither Terminal nor a new
// launch repeats the turn.
func TestLaunchDirectTurnFailed(t *testing.T) {
	for _, c := range []struct {
		err    error
		reason string
	}{{errors.New("boom"), "turn_error"}, {fmt.Errorf("%w: killed", ErrTurnTimeout), "timeout"}, {fmt.Errorf("%w: x", ErrTurnInterrupted), "interrupted"}} {
		t.Run(c.reason, func(t *testing.T) {
			l := &fakeDirect{direct: true, session: "sess-f", err: c.err}
			dir := t.TempDir()
			a, b := deliveryPair(t, dir, nil, l)
			m := ask(t, a, b, "fail me")
			a.launchDue(context.Background(), time.Now().Add(launchGrace+time.Second))
			a.directWG.Wait()
			waitAttempts(t, b, m, AttemptLaunchRequested, AttemptLaunchFailed+":"+c.reason, AttemptNeedsHuman)
			if p, _ := a.Unread("", "", 10); len(p.Messages) != 1 {
				t.Fatalf("unread %+v", p.Messages)
			}
			if len(a.launchHeld()) != 0 || len(l.all()) != 0 {
				t.Fatalf("claim %v terminal %d", a.launchHeld(), len(l.all()))
			}
			if l, _ := a.leases.get(m.ID); l.State != LeaseFailed || l.Owner != "sess-f" {
				t.Fatalf("lease %+v", l)
			}
			// Not launched for again either: the turn may have acted in part.
			a.launchDue(context.Background(), time.Now().Add(launchDebounce+launchGrace+time.Minute))
			a.directWG.Wait()
			if len(l.allRuns()) != 1 || len(l.all()) != 0 {
				t.Fatalf("relaunched: runs %d terminal %d", len(l.allRuns()), len(l.all()))
			}
			if _, err := a.RegisterSession(SessionRequest{SessionID: "s-h", Provider: "claude", Folder: dir}); err != nil {
				t.Fatal(err)
			}
			// Durable: after a restart it is still not launched for, and
			// needs_human is not reported again.
			restartLaunchState(t, a)
			a.deliv.mu.Lock()
			resent := a.deliv.sent[m.ID+"|"+AttemptNeedsHuman]
			a.deliv.mu.Unlock()
			if !resent {
				t.Fatal("needs_human not kept")
			}
			a.launchDue(context.Background(), time.Now().Add(2*launchDebounce+launchGrace+time.Minute))
			a.directWG.Wait()
			if len(l.allRuns()) != 1 || len(l.all()) != 0 {
				t.Fatalf("relaunched after restart: runs %d terminal %d", len(l.allRuns()), len(l.all()))
			}
			// Only the launch is suppressed: the hooks deliver it (a person
			// decides).
			if _, err := a.RegisterSession(SessionRequest{SessionID: "s-h", Provider: "claude", Folder: dir}); err != nil {
				t.Fatal(err)
			}
			if got, _ := a.Claim(ClaimRequest{IDs: []string{m.ID}, SessionID: "s-h"}); len(got) != 1 {
				t.Fatalf("hooks cannot take it: %v", got)
			}
			// Pruned once read.
			if _, err := a.Ack("", AckRequest{IDs: []string{m.ID}, SessionID: "s-h"}); err != nil {
				t.Fatal(err)
			}
			a.pruneLaunchState(time.Now())
			restartLaunchState(t, a)
			a.deliv.mu.Lock()
			left := len(a.deliv.spent)
			a.deliv.mu.Unlock()
			if left != 0 {
				t.Fatalf("read message not pruned: %d", left)
			}
		})
	}
}

// restartLaunchState drops a's in-memory launch state and claims and loads
// them again from its data directory, as a restart does.
func restartLaunchState(t *testing.T, a *testNode) {
	t.Helper()
	a.sess.claimMu.Lock()
	clear(a.sess.claims)
	a.sess.claimMu.Unlock()
	a.deliv = newDeliveryState()
	if err := a.loadLaunchState(); err != nil {
		t.Fatal(err)
	}
}

// Spent messages older than spentKeep are pruned even while unread.
func TestLaunchSpentExpires(t *testing.T) {
	a, b := deliveryPair(t, t.TempDir(), nil, &fakeDirect{})
	m := ask(t, a, b, "old")
	now := time.Now()
	a.spend([]string{m.ID}, now.Add(-spentKeep-time.Hour), AttemptNeedsHuman)
	a.spend([]string{"other-unread-gone"}, now)
	a.pruneLaunchState(now)
	restartLaunchState(t, a)
	a.deliv.mu.Lock()
	n := len(a.deliv.spent)
	a.deliv.mu.Unlock()
	if n != 0 {
		t.Fatalf("not pruned: %d", n)
	}
}

// A turn that succeeded is confirmed only once its messages are acknowledged:
// a failed ack is retried; one that keeps failing keeps them claimed by the
// opened session (no other session, hook or launch takes them), durably, and
// is retried later until it succeeds (launch_confirmed).
func TestLaunchDirectAckRetry(t *testing.T) {
	for _, fails := range []int{launchAckTries - 1, launchAckTries} {
		t.Run(fmt.Sprint(fails), func(t *testing.T) {
			l := &fakeDirect{direct: true, session: "sess-a"}
			dir := t.TempDir()
			a, b := deliveryPair(t, dir, nil, l)
			var calls atomic.Int32
			var broken atomic.Bool
			broken.Store(true)
			ackFn := func(req AckRequest) error {
				if int(calls.Add(1)) <= fails || (fails >= launchAckTries && broken.Load()) {
					return errors.New("store busy")
				}
				_, err := a.Ack("", req)
				return err
			}
			a.launchAck.Store(&ackFn)
			m := ask(t, a, b, "ack me")
			a.launchDue(context.Background(), time.Now().Add(launchGrace+time.Second))
			a.directWG.Wait()
			a.deliv.mu.Lock()
			spent := a.deliv.isSpent(m.ID)
			a.deliv.mu.Unlock()
			unread, _ := a.Unread("", "", 10)
			if fails < launchAckTries {
				waitAttempts(t, b, m, AttemptLaunchRequested, AttemptLaunchConfirmed)
				if !spent || len(unread.Messages) != 0 {
					t.Fatalf("spent %v unread %+v", spent, unread.Messages)
				}
				return
			}
			if len(unread.Messages) != 1 || !a.launchHeld()[m.ID] || len(l.all()) != 0 {
				t.Fatalf("unread %d held %v terminal %d", len(unread.Messages), a.launchHeld(), len(l.all()))
			}
			// Held by the opened session, across a restart: no other session
			// sees or claims it, and no launch opens for it.
			restartLaunchState(t, a)
			if !a.launchHeld()[m.ID] {
				t.Fatal("ack job not restored")
			}
			if _, err := a.RegisterSession(SessionRequest{SessionID: "s-other", Provider: "claude", Folder: dir}); err != nil {
				t.Fatal(err)
			}
			if p, _ := a.UnreadFor(dir, "s-other", "", 10); len(p.Messages) != 0 {
				t.Fatalf("another session sees it: %+v", p.Messages)
			}
			if got, _ := a.Claim(ClaimRequest{IDs: []string{m.ID}, SessionID: "s-other"}); len(got) != 0 {
				t.Fatalf("another session claimed it: %v", got)
			}
			a.retryLaunchAcks(context.Background(), time.Now()) // due (restored), still failing
			if len(a.launchHeld()) != 1 {
				t.Fatalf("dropped while failing: %v", a.launchHeld())
			}
			broken.Store(false)
			a.retryLaunchAcks(context.Background(), time.Now().Add(launchAckRetry+time.Second))
			waitAttempts(t, b, m, AttemptLaunchRequested, AttemptLaunchConfirmed)
			res, _ := a.Ack("", AckRequest{IDs: []string{m.ID}})
			a.deliv.mu.Lock()
			jobs := len(a.deliv.acks)
			a.deliv.mu.Unlock()
			if len(res) != 1 || res[0].WasUnread || res[0].Assigned != "session:sess-a" || jobs != 0 || len(a.launchHeld()) != 0 {
				t.Fatalf("ack %+v jobs %d held %v", res, jobs, a.launchHeld())
			}
		})
	}
}

// A folder occupied by a session that is not registered opens nothing
// (needs_human), neither directly nor as the Terminal fallback of a desktop
// launch that failed to start; a Terminal start error does not spend the
// message.
func TestLaunchOccupied(t *testing.T) {
	var occupied atomic.Bool
	occupied.Store(true)
	l := &fakeDirect{direct: true, err: errors.New("spawn failed")}
	dir := t.TempDir()
	a, b := deliveryPair(t, dir, nil, l)
	a.occupied = func(string, time.Time) bool { return occupied.Load() }
	m := ask(t, a, b, "someone is here")
	ctx := context.Background()
	t0 := time.Now().Add(launchGrace + time.Second)
	a.launchDue(ctx, t0)
	a.directWG.Wait()
	if len(l.allRuns()) != 0 || len(l.all()) != 0 {
		t.Fatalf("launched into an occupied folder: runs %d terminal %d", len(l.allRuns()), len(l.all()))
	}
	waitAttempts(t, b, m, AttemptNeedsHuman)

	// Free: the desktop launch fails before its turn starts; the folder is
	// occupied by then, so no Terminal either.
	occupied.Store(false)
	l.during = func() { occupied.Store(true) }
	a.launchDue(ctx, t0.Add(time.Second))
	a.directWG.Wait()
	if len(l.allRuns()) != 1 || len(l.all()) != 0 {
		t.Fatalf("fallback into an occupied folder: runs %d terminal %d", len(l.allRuns()), len(l.all()))
	}

	// Terminal only, start error: reported, not spent.
	occupied.Store(false)
	a.SetLaunchMode(LaunchTerminal)
	l.mu.Lock()
	l.err = ErrNoTerminal
	l.mu.Unlock()
	a.launchDue(ctx, t0.Add(launchDebounce+launchGrace+time.Minute))
	a.deliv.mu.Lock()
	spent := a.deliv.isSpent(m.ID)
	a.deliv.mu.Unlock()
	if len(l.all()) != 1 || spent {
		t.Fatalf("terminal %d spent %v", len(l.all()), spent)
	}
}

// The occupancy check reads Claude Code's transcripts and Codex's rollouts:
// recent activity in the folder (a Codex one also in a subfolder) occupies it.
func TestAgentOccupied(t *testing.T) {
	if got := claudeProjectDir(`E:\DEV\agent-link\.data_x y`); got != "E--DEV-agent-link--data-x-y" {
		t.Fatalf("claudeProjectDir %q", got)
	}
	claude, codex, dir := t.TempDir(), t.TempDir(), t.TempDir()
	now := time.Now()
	if agentOccupied(claude, codex, dir, now) {
		t.Fatal("empty homes occupy")
	}
	proj := filepath.Join(claude, "projects", claudeProjectDir(dir))
	if err := os.MkdirAll(proj, 0o700); err != nil {
		t.Fatal(err)
	}
	tr := filepath.Join(proj, "11111111-2222-3333-4444-555555555555.jsonl")
	if err := os.WriteFile(tr, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !agentOccupied(claude, codex, dir, now) {
		t.Fatal("a fresh Claude transcript does not occupy")
	}
	if agentOccupied(claude, codex, dir, now.Add(occupiedWithin+time.Minute)) {
		t.Fatal("an old Claude transcript occupies")
	}
	day := now.Local()
	sub := filepath.Join(codex, "sessions", day.Format("2006"), day.Format("01"), day.Format("02"))
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"cwd": filepath.Join(dir, "sub")}})
	if err := os.WriteFile(filepath.Join(sub, "rollout-x.jsonl"), append(meta, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if !agentOccupied("", codex, dir, now) {
		t.Fatal("a fresh Codex rollout in the folder does not occupy")
	}
	if agentOccupied("", codex, t.TempDir(), now) {
		t.Fatal("a Codex rollout of another folder occupies")
	}
}

// A thread that got a seat while the sweep ran is kept: each is looked at again
// right before its archival.
func TestCodexArchiveOrphansChecksAgain(t *testing.T) {
	home := &codexHome{listed: []map[string]any{{"id": "orphan", "preview": SeatIntroPrefix + "Codex»", "updatedAt": int64(1)}}}
	home.add("orphan", "", ourTurn("t1", 1))
	rec := openRecord(t, filepath.Join(t.TempDir(), "r.json"))
	rec.addTurn("orphan", "t1")
	asked := 0
	var archived []string
	err := home.serve(t, func(ctx context.Context, r io.Reader, w io.Writer) (err error) {
		archived, err = CodexArchiveOrphans(ctx, r, w, "1.0", func(string) bool { asked++; return asked > 1 }, time.Now(), rec, anyClaim)
		return err
	})
	if err != nil || len(archived) != 0 || len(home.changes) != 0 {
		t.Fatalf("archived %v (%v), requests %v", archived, err, home.changes)
	}
}
