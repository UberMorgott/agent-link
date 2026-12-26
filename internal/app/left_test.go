package app

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/UberMorgott/agent-link/internal/config"
	"github.com/UberMorgott/agent-link/internal/settings"
)

// leftData makes a left folder, left at at, of node alice alone with one message
// and a seat: of a local project.
func leftData(t *testing.T, a *App, at time.Time) string {
	t.Helper()
	pid, err := config.NewProjectID()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(a.leftRoot(), pid+"-"+strconv.FormatInt(at.Unix(), 10))
	for name, data := range map[string]string{
		"node_id":                  "n1\n",
		"members.json":             `[{"name":"alice","id":"n1","ver":1,"removed":true,"left":true,"app":"0.6.50"}]`,
		"seats.json":               `[{"id":"seat-1","provider":"codex","label":"Codex"}]`,
		"chats/c1/chat.json":       `{"id":"c1","participants":["alice"]}`,
		"chats/c1/messages/1.json": `{"seq":1,"message":{"id":"1","from":"alice","to":"","participants":["alice"]}}`,
	} {
		putLeft(t, dir, name, data)
	}
	return dir
}

func putLeft(t *testing.T, dir, name, data string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, []byte(data), 0o600)); err != nil {
		t.Fatal(err)
	}
}

func exists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

// sweepAt sweeps the left data at at, with runs every day since from.
func sweepAt(t *testing.T, a *App, from, at time.Time) leftSweep {
	t.Helper()
	clock := ticks(a, from, at)
	a.threads.Tick(at)
	return a.sweepLeft(t.Context(), clock)
}

// Left data goes leftKeptFor after it was left when it is of this computer alone;
// any other, and what nobody can tell, stays.
func TestSweepLeft(t *testing.T) {
	h := projectsHarness(t, "alice", "")
	a := h.app
	now := time.Now()
	a.threads.Tick(now)
	left := now.Add(time.Hour)
	due := left.Add(leftKeptFor + time.Second)
	gone := map[string]string{"old build": leftData(t, a, left), "local": leftData(t, a, left)}
	putLeft(t, gone["local"], leftScopeFile, settings.ProjectScopeLocal)
	putLeft(t, gone["local"], "members.json", `broken`) // its scope is enough
	gone["cut off"] = leftData(t, a, left)
	putLeft(t, gone["cut off"], leftScopeFile, settings.ProjectScopeLocal)
	if err := errors.Join(os.Remove(filepath.Join(gone["cut off"], "members.json")), os.RemoveAll(filepath.Join(gone["cut off"], "chats"))); err != nil {
		t.Fatal(err)
	}
	gone["numbered"] = leftData(t, a, left)
	if err := os.Rename(gone["numbered"], gone["numbered"]+"-1"); err != nil {
		t.Fatal(err)
	}
	gone["numbered"] += "-1"

	kept := map[string]string{"young": leftData(t, a, left.Add(time.Hour)), "from the future": leftData(t, a, due.Add(day))}
	shared, unsure := 0, 0
	for name, f := range map[string][2]string{
		"network":             {leftScopeFile, settings.ProjectScopeNetwork},
		"another member":      {"members.json", `[{"name":"alice","id":"n1","ver":1,"app":"0.6.50"},{"name":"bob","id":"n2","ver":1,"removed":true}]`},
		"foreign message":     {"chats/c1/messages/2.json", `{"seq":2,"message":{"id":"2","from":"bob","to":"alice"}}`},
		"message for another": {"chats/c1/messages/2.json", `{"seq":2,"message":{"id":"2","from":"alice","to":"bob"}}`},
		"foreign participant": {"chats/c1/chat.json", `{"id":"c1","participants":["alice","bob"]}`},
		"foreign inbox":       {"inbox/3.json", `{"message":{"id":"3","from":"bob","to":"alice"}}`},
		"sent to another":     {"sent/bob/4.json", `{"id":"4","from":"alice","to":"bob"}`},
		"queued for another":  {"outbox/bob/4.json", `{"id":"4","from":"alice","to":"bob"}`},
		"held by another":     {"chats/c1/held.json", `{"k":{"id":"5","from":"bob","to":""}}`},
	} {
		kept[name] = leftData(t, a, left)
		putLeft(t, kept[name], f[0], f[1])
		shared++
	}
	for name, f := range map[string][2]string{
		"no seat":              {"seats.json", `[]`},
		"seats of any project": {"members.json", `[{"name":"alice","id":"n1","ver":1,"app":"0.6.49"}]`},
		"unknown version":      {"members.json", `[{"name":"alice","id":"n1","ver":1,"app":"0.7.0-dev"}]`},
		"unknown scope":        {leftScopeFile, ""},
		"other node id":        {"node_id", "n2"},
		"no members":           {"members.json", `[]`},
		"unreadable members":   {"members.json", `{`},
		"unreadable message":   {"chats/c1/messages/2.json", `{`},
		"empty message":        {"chats/c1/messages/2.json", `{}`},
		"corrupt file":         {"chats/c1/messages/2.json.bad", `{`},
		"unknown file":         {"areas.json", `{}`},
	} {
		kept[name] = leftData(t, a, left)
		putLeft(t, kept[name], f[0], f[1])
		unsure++
	}
	for name, base := range map[string]string{"odd name": "notes-1", "no project id": strings.Repeat("A", 25) + "1-" + strconv.FormatInt(left.Unix(), 10),
		"suffix": filepath.Base(leftData(t, a, left)) + "-old"} {
		kept[name] = filepath.Join(a.leftRoot(), base)
		putLeft(t, kept[name], leftScopeFile, settings.ProjectScopeLocal)
		unsure++
	}
	s := sweepAt(t, a, now, due)
	for name, dir := range gone {
		if exists(t, dir) {
			t.Errorf("%s: kept", name)
		}
	}
	for name, dir := range kept {
		if !exists(t, dir) {
			t.Errorf("%s: deleted", name)
		}
	}
	// The folder the odd suffix was made from is due too.
	if want := (leftSweep{deleted: len(gone) + 1, young: 2, shared: shared, unsure: unsure}); s != want {
		t.Fatalf("swept %+v, want %+v", s, want)
	}
	keptLast := a.logLeft(s, leftSweep{})
	if again := sweepAt(t, a, due, due); again.deleted != 0 || a.logLeft(again, keptLast) != keptLast {
		t.Fatalf("swept again %+v, kept %+v", again, keptLast)
	}
}

// Nothing is deleted by a clock that jumped, before the run or in it, or without
// a look at it (Tick); the days count from the jump then.
func TestSweepLeftClock(t *testing.T) {
	h := projectsHarness(t, "alice", "")
	a := h.app
	now := time.Now()
	dir := leftData(t, a, now)
	at := func(at time.Time) leftSweep {
		return a.sweepLeft(t.Context(), func() time.Time { return at })
	}
	jumped := now.Add(31 * day)
	if s := at(jumped); s.deleted != 0 || s != (leftSweep{}) {
		t.Fatalf("without a look at the clock: %+v", s)
	}
	a.threads.Tick(now)
	a.threads.Tick(jumped)
	if s := at(jumped); s.deleted != 0 || s.young != 1 {
		t.Fatalf("after a jump: %+v", s)
	}
	if s := sweepAt(t, a, jumped, jumped.Add(leftKeptFor-time.Hour)); s.deleted != 0 {
		t.Fatalf("before %v after the jump: %+v", leftKeptFor, s)
	}
	due := jumped.Add(leftKeptFor + time.Hour)
	a.threads.Tick(due)
	calls := 0
	if s := a.sweepLeft(t.Context(), func() time.Time { calls++; return due.Add(time.Duration(calls-1) * 2 * time.Hour) }); s.deleted != 0 {
		t.Fatalf("the clock jumped in the run: %+v", s)
	}
	if s := at(due); s.deleted != 1 || exists(t, dir) {
		t.Fatalf("with a clock that is right: %+v", s)
	}
}

// No link is followed out of .left: a link there is no left folder, one in a
// folder goes alone, and .left itself must be a folder.
func TestSweepLeftLinks(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("junctions")
	}
	junction := func(link, target string) {
		t.Helper()
		if out, err := exec.CommandContext(t.Context(), "cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil { // #nosec G204 -- test folders
			t.Fatalf("mklink: %v %s", err, out)
		}
	}
	h := projectsHarness(t, "alice", "")
	a := h.app
	now := time.Now()
	a.threads.Tick(now)
	due := now.Add(leftKeptFor + time.Hour)
	outside := leftData(t, a, now)
	putLeft(t, outside, leftScopeFile, settings.ProjectScopeLocal)
	name := filepath.Base(outside)
	moved := filepath.Join(t.TempDir(), "outside")
	if err := os.Rename(outside, moved); err != nil {
		t.Fatal(err)
	}
	junction(filepath.Join(a.leftRoot(), name), moved)
	inner := leftData(t, a, now)
	putLeft(t, inner, leftScopeFile, settings.ProjectScopeLocal)
	junction(filepath.Join(inner, "chats", "link"), moved)
	old := leftData(t, a, now) // without a scope a link in it leaves it unsure
	junction(filepath.Join(old, "attachments"), moved)
	if s := sweepAt(t, a, now, due); s != (leftSweep{deleted: 1, unsure: 2}) || exists(t, inner) || !exists(t, old) {
		t.Fatalf("swept %+v", s)
	}
	if !exists(t, filepath.Join(moved, "members.json")) || !exists(t, filepath.Join(moved, "chats", "c1", "messages", "1.json")) {
		t.Fatal("a link was followed")
	}
	if err := os.Rename(a.leftRoot(), moved+"-root"); err != nil {
		t.Fatal(err)
	}
	junction(a.leftRoot(), moved+"-root")
	putLeft(t, filepath.Join(moved+"-root", filepath.Base(inner)), leftScopeFile, settings.ProjectScopeLocal)
	if s := sweepAt(t, a, due, due); s != (leftSweep{}) {
		t.Fatalf("a linked .left was swept: %+v", s)
	}
}

// A network project that nobody joined looks alone too: it stays, noted or not.
// A note there already is not written to, a link is no note, and linked data or a
// linked .left is not used.
func TestMoveToLeft(t *testing.T) {
	h := projectsHarness(t, "alice", "")
	a := h.app
	now := time.Now()
	a.threads.Tick(now)
	project := func() (pid, dir string) {
		t.Helper()
		pid, err := config.NewProjectID()
		if err != nil {
			t.Fatal(err)
		}
		return pid, a.projectDir(pid)
	}
	move := func(pid, scope string) string {
		t.Helper()
		if err := a.moveToLeft(pid, scope); err != nil {
			t.Fatal(err)
		}
		left, _ := filepath.Glob(filepath.Join(a.leftRoot(), pid+"-*"))
		if len(left) != 1 {
			t.Fatalf("left data: %v", left)
		}
		return left[0]
	}
	kept := map[string]string{}
	for name, scope := range map[string]string{"network": settings.ProjectScopeNetwork, "not noted": ""} {
		b := newBinding(t, repoDir(t))
		a.mu.Lock()
		err := a.addProjectLocked(t.Context(), b, name)
		a.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if err := a.LeaveProject(b.ID); err != nil {
			t.Fatal(err)
		}
		left, _ := filepath.Glob(filepath.Join(a.leftRoot(), b.ID+"-*"))
		if len(left) != 1 {
			t.Fatalf("%s: left data: %v", name, left)
		}
		if scope == "" {
			if err := os.Remove(filepath.Join(left[0], leftScopeFile)); err != nil {
				t.Fatal(err)
			}
		}
		kept[name] = left[0]
	}
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte(settings.ProjectScopeNetwork), 0o600); err != nil {
		t.Fatal(err)
	}
	pid, dir := project()
	putLeft(t, dir, "data", "x")
	if err := os.Link(outside, filepath.Join(dir, leftScopeFile)); err != nil {
		t.Fatal(err)
	}
	kept["another note"] = move(pid, settings.ProjectScopeLocal)
	pid, dir = project()
	seated := leftData(t, a, now.Add(-day))
	if err := os.Rename(seated, dir); err != nil {
		t.Fatal(err)
	}
	kept["orphan joined again"] = move(pid, leftUnknown) // its seat would prove it local
	raw, err := os.ReadFile(outside)                     // #nosec G304 -- a test file
	if err != nil || string(raw) != settings.ProjectScopeNetwork {
		t.Fatalf("a note was written to: %q, %v", raw, err)
	}
	if s := sweepAt(t, a, now, now.Add(leftKeptFor+time.Hour)); s != (leftSweep{shared: 1, unsure: 3}) {
		t.Fatalf("swept %+v", s)
	}
	for name, dir := range kept {
		if !exists(t, dir) {
			t.Errorf("%s: deleted", name)
		}
	}
	if runtime.GOOS != "windows" {
		return
	}
	junction := func(link, target string) {
		t.Helper()
		if out, err := exec.CommandContext(t.Context(), "cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil { // #nosec G204 -- test folders
			t.Fatalf("mklink: %v %s", err, out)
		}
	}
	target := t.TempDir()
	pid, dir = project()
	junction(dir, target)
	if err := a.moveToLeft(pid, settings.ProjectScopeLocal); err == nil || exists(t, filepath.Join(target, leftScopeFile)) {
		t.Fatalf("linked data was used: %v", err)
	}
	if err := os.Rename(a.leftRoot(), a.leftRoot()+"-was"); err != nil {
		t.Fatal(err)
	}
	junction(a.leftRoot(), target)
	pid, dir = project()
	putLeft(t, dir, "data", "x")
	if err := a.moveToLeft(pid, settings.ProjectScopeLocal); err == nil || !exists(t, filepath.Join(dir, "data")) || exists(t, filepath.Join(dir, leftScopeFile)) {
		t.Fatalf("a linked .left was used: %v", err)
	}
}
