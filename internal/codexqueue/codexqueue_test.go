package codexqueue

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/UberMorgott/agent-link/internal/testenv"
)

// The test binary doubles as a fake codex: with FAKE_CODEX_VERSION set it
// answers `--version` with that version, and `queue ...` writes its arguments
// and CODEX_HOME to FAKE_CODEX_OUT (FAKE_CODEX_FAIL: fails instead;
// FAKE_CODEX_DAEMON: fails as codex does when it misses the running daemon,
// unless --remote names it).
func TestMain(m *testing.M) {
	if v := os.Getenv("FAKE_CODEX_VERSION"); v != "" && len(os.Args) > 1 && !strings.HasPrefix(os.Args[1], "-test.") {
		os.Exit(fakeCodex(v, os.Args[1:]))
	}
	testenv.Isolate()(m.Run())
}

func fakeCodex(version string, args []string) int {
	switch args[0] {
	case "--version":
		fmt.Println("codex-cli " + version)
		return 0
	case "queue":
		if os.Getenv("FAKE_CODEX_FAIL") != "" {
			fmt.Fprintln(os.Stderr, "thread not found")
			return 1
		}
		if os.Getenv("FAKE_CODEX_DAEMON") != "" && !strings.HasSuffix(strings.Join(args, " "), " --remote unix://") {
			fmt.Fprintln(os.Stderr, "warning: unexpected EOF on startup")
			fmt.Fprintln(os.Stderr, "Error: cannot queue through an embedded app server while a local app-server daemon is running; remove configuration overrides or use --remote")
			return 1
		}
		line := strings.Join(args, "|") + "|home=" + os.Getenv("CODEX_HOME")
		if err := os.WriteFile(os.Getenv("FAKE_CODEX_OUT"), []byte(line), 0o600); err != nil {
			return 2
		}
		if os.Getenv("FAKE_CODEX_HANG") != "" {
			time.Sleep(time.Minute)
		}
		if os.Getenv("FAKE_CODEX_LOST") != "" {
			fmt.Println(daemonMissed)
			fmt.Fprintln(os.Stderr, "response lost:", daemonMissed)
			return 1
		}
		return 0
	}
	return 2
}

// fake returns a Queue whose only real candidate is the fake codex of version.
func fake(t *testing.T, version string) (*Queue, string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "queued.txt")
	t.Setenv("FAKE_CODEX_VERSION", version)
	t.Setenv("FAKE_CODEX_OUT", out)
	q := NewWith(func() []string { return []string{filepath.Join(t.TempDir(), "missing.exe"), exe} })
	q.Check(context.Background(), true)
	return q, out
}

func TestQueueWake(t *testing.T) {
	q, out := fake(t, "0.155.1")
	if !q.Ready() {
		t.Fatal("codex 0.155.1 not ready")
	}
	if _, v := q.Binary(); v != "0.155.1" {
		t.Fatalf("version %q", v)
	}
	home := t.TempDir()
	if err := q.Wake(context.Background(), home, "thread-1", "agent-link: 2 новых сообщения — прочитай их"); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out) //nolint:gosec // G304: the test's own temp file
	if err != nil {
		t.Fatal(err)
	}
	want := "queue|--thread|thread-1|--message|agent-link: 2 новых сообщения — прочитай их|home=" + home
	if string(got) != want {
		t.Fatalf("codex ran with %q, want %q", got, want)
	}
	if err := q.Wake(context.Background(), home, "-x", "hi"); err == nil {
		t.Fatal("a thread id like a flag was queued")
	}

	// A failed wake: not Ready until its backoff passes, which grows up to the
	// last of downFor and starts over after a wake that worked.
	clock := time.Now()
	q.now = func() time.Time { return clock }
	fail := func(wait time.Duration) {
		t.Helper()
		if err := q.Wake(context.Background(), "", "thread-1", "hi"); err == nil || errors.Is(err, ErrUnconfirmed) || !strings.Contains(err.Error(), "thread not found") {
			t.Fatalf("failed wake: %v", err)
		}
		clock = clock.Add(wait - time.Second)
		if q.Ready() {
			t.Fatalf("ready before %v passed", wait)
		}
		clock = clock.Add(time.Second)
		if !q.Ready() {
			t.Fatalf("not ready after %v", wait)
		}
	}
	t.Setenv("FAKE_CODEX_FAIL", "1")
	for _, wait := range downFor {
		fail(wait)
	}
	fail(downFor[len(downFor)-1])
	t.Setenv("FAKE_CODEX_FAIL", "")
	if err := q.Wake(context.Background(), "", "thread-1", "hi"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_CODEX_FAIL", "1")
	fail(downFor[0])
}

// Codex that misses the running daemon is run again with the daemon named.
func TestQueueWakeDaemonMissed(t *testing.T) {
	q, out := fake(t, "0.180.0")
	t.Setenv("FAKE_CODEX_DAEMON", "1")
	home := t.TempDir()
	if err := q.Wake(context.Background(), home, "thread-1", "hi"); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(out) //nolint:gosec // G304: the test's own temp file
	if want := "queue|--thread|thread-1|--message|hi|--remote|unix://|home=" + home; string(got) != want {
		t.Fatalf("codex ran with %q, want %q", got, want)
	}
	if !q.Ready() {
		t.Fatal("not ready after a wake that worked")
	}
}

// The prompt reaches codex as one argument, byte for byte: several lines,
// quotes, backslashes and shell characters (Windows: exec's argv quoting),
// up to MaxMessage even when escaping doubles it; a longer one is refused
// without marking codex down.
func TestQueueWakeArgv(t *testing.T) {
	q, out := fake(t, "0.155.1")
	for _, text := range []string{
		"agent-link: новые сообщения (1). [agent-link wake ab12]\n\nОт bob, id m1:\nsay \"hi\" to C:\\dir\\ & 100% ^ ! <x> 'q'\r\n\ttab\\",
		`\\"` + strings.Repeat(`\"`, MaxMessage/2-2),
		strings.Repeat("я", MaxMessage),
	} {
		if err := q.Wake(context.Background(), "", "thread-1", text); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(out) //nolint:gosec // G304: the test's own temp file
		if err != nil {
			t.Fatal(err)
		}
		if want := "queue|--thread|thread-1|--message|" + text + "|home=" + os.Getenv("CODEX_HOME"); string(got) != want {
			t.Fatalf("codex got %d bytes, want %d: %.200q", len(got), len(want), got)
		}
	}
	if err := q.Wake(context.Background(), "", "thread-1", strings.Repeat("x", MaxMessage+1)); err == nil {
		t.Fatal("an over-long message was queued")
	}
	if !q.Ready() {
		t.Fatal("an over-long message marked codex down")
	}
}

func TestQueueNeedsNewCodex(t *testing.T) {
	q, _ := fake(t, "0.148.9")
	if q.Ready() {
		t.Fatal("codex 0.148.9 is ready")
	}
	if err := q.Wake(context.Background(), "", "thread-1", "hi"); err == nil {
		t.Fatal("woke without a usable codex")
	}
	none := NewWith(func() []string { return nil })
	none.Check(context.Background(), false)
	if none.Ready() {
		t.Fatal("ready with no codex")
	}
}

func TestAtLeast(t *testing.T) {
	for v, want := range map[string]bool{
		"0.149.0": true, "0.155.1": true, "v0.150.0-alpha.1": true, "1.0": true, "0.149": true,
		"0.148.9": false, "0.9.0": false, "": false, "x.y": false, "0": false,
	} {
		if got := AtLeast(v, MinVersion); got != want {
			t.Errorf("AtLeast(%q) = %v, want %v", v, got, want)
		}
	}
}

// Images go with the prompt as --image flags, absolute paths only.
func TestQueueWakeImages(t *testing.T) {
	q, out := fake(t, "0.155.1")
	img := filepath.Join(t.TempDir(), "a b.png")
	if err := q.WakeImages(context.Background(), "", "thread-1", "look", []string{img}); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(out) //nolint:gosec // G304: the test's own temp file
	if want := "queue|--thread|thread-1|--message|look|--image|" + img + "|home=" + os.Getenv("CODEX_HOME"); string(got) != want {
		t.Fatalf("codex ran with %q, want %q", got, want)
	}
	for _, bad := range []string{"rel.png", "-x"} {
		if err := q.WakeImages(context.Background(), "", "thread-1", "look", []string{bad}); err == nil {
			t.Fatalf("image %q queued", bad)
		}
	}
}

func TestQueueLostResponseDoesNotResubmit(t *testing.T) {
	q, out := fake(t, "0.180.0")
	t.Setenv("FAKE_CODEX_LOST", "1")
	err := q.Wake(t.Context(), t.TempDir(), "thread-1", "hi")
	if !errors.Is(err, ErrUnconfirmed) || !q.Ready() {
		t.Fatalf("lost response: %v", err)
	}
	got, err := os.ReadFile(out) //nolint:gosec // G304: the test's own output file
	if err != nil || strings.Contains(string(got), "--remote") {
		t.Fatalf("unexpected submission %q: %v", got, err)
	}
}

func TestQueueFailureClassification(t *testing.T) {
	for _, msg := range []string{"Error: thread not found", "Error: connection refused", "SQLite error: database locked", "error: invalid argument"} {
		if responseLost(msg) || daemonRefused(msg) {
			t.Errorf("ordinary failure: %s", msg)
		}
	}
	for _, msg := range []string{"Error: EOF", "unexpected EOF", "broken pipe", "lost response", "connection reset by peer"} {
		if !responseLost(msg) {
			t.Errorf("possible submission: %s", msg)
		}
	}
	for _, msg := range []string{"prefix " + daemonMissed, daemonMissed + " suffix", daemonMissed + "\nError: other", "error: other\r\n" + daemonMissed} {
		if daemonRefused(msg) {
			t.Errorf("unsafe daemon retry: %s", msg)
		}
	}
}

func TestQueueCanceledAfterSubmit(t *testing.T) {
	q, out := fake(t, "0.180.0")
	t.Setenv("FAKE_CODEX_HANG", "1")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- q.Wake(ctx, "", "thread-1", "hi") }()
	for {
		if _, err := os.Stat(out); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("queue stopped before submission: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	if err := <-done; !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("canceled after submission: %v", err)
	}
}
