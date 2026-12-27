package node

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"testing"
	"time"
)

const fakeTurnEnv = "AGENTLINK_FAKE_TURN"

// The timings of fakeTurn: it works for longer than the silence bound, and says
// something far more often than that.
const (
	fakeSilence = 3 * time.Second
	fakeWork    = 5 * time.Second
	fakeBeat    = 200 * time.Millisecond
)

// fakeTurn is this test binary acting as claude, codex or agy (TestMain, by its
// arguments): mode "beats" prints an event every fakeBeat for fakeWork and ends
// its turn, "mute" prints nothing after the turn's start.
func fakeTurn(mode string, args []string) int {
	first, beat, last := []string{`{"type":"system","subtype":"init","session_id":"s-1"}`}, `{"type":"assistant"}`, `{"type":"result","subtype":"success","result":"done"}`
	switch {
	case slices.Contains(args, "app-server"):
		in := bufio.NewScanner(os.Stdin)
		for in.Scan() {
			var req struct {
				ID     int    `json:"id"`
				Method string `json:"method"`
			}
			_ = json.Unmarshal(in.Bytes(), &req)
			switch req.Method {
			case "initialize":
				fmt.Printf(`{"id":%d,"result":{}}`+"\n", req.ID)
			case "thread/resume":
				fmt.Printf(`{"id":%d,"result":{"thread":{"id":"s-1"}}}`+"\n", req.ID)
			}
			if req.Method == "turn/start" {
				fmt.Printf(`{"id":%d,"result":{"turn":{"id":"t-1"}}}`+"\n", req.ID)
				break
			}
		}
		first = []string{`{"method":"turn/started","params":{"threadId":"s-1","turn":{"id":"t-1"}}}`}
		beat = `{"method":"item/agentMessage/delta","params":{}}`
		last = `{"method":"turn/completed","params":{"threadId":"s-1","turn":{"id":"t-1","status":"completed"}}}`
	case slices.Contains(args, "exec"):
		first = []string{`{"type":"thread.started","thread_id":"s-1"}`, `{"type":"turn.started"}`}
		beat, last = `{"type":"item.updated"}`, `{"type":"turn.completed"}`
	case slices.Contains(args, "--no-server"):
		first = []string{`{"event":"init","conversation_id":"s-1"}`}
		beat, last = `{"event":"step_update"}`, `{"event":"result","result":{"status":"SUCCESS","response":"done"}}`
	}
	for _, line := range first {
		fmt.Println(line)
	}
	if mode == "mute" {
		time.Sleep(time.Minute)
	}
	for end := time.Now().Add(fakeWork); time.Now().Before(end); time.Sleep(fakeBeat) {
		fmt.Println(beat)
	}
	fmt.Println(last)
	_, _ = io.Copy(io.Discard, os.Stdin) // app-server ends with its input
	return 0
}

// A turn has no time limit while its agent prints anything; one that falls
// silent is killed as timed out. Every provider's way to run a turn.
func TestTurnEndsBySilenceOnly(t *testing.T) {
	for name, spec := range map[string]LaunchSpec{
		"claude":       {Provider: ProviderClaude},
		"codex exec":   {Provider: ProviderCodex},
		"codex resume": {Provider: ProviderCodex, ResumeID: "s-1"},
		"agy":          {Provider: ProviderAgy},
	} {
		spec.ProgramPath, spec.Folder, spec.Prompt, spec.Seat, spec.NoOpen = os.Args[0], t.TempDir(), "x", "seat-1", true
		run := func(t *testing.T, mode string) (time.Duration, error) {
			t.Parallel()
			spec := spec
			spec.Env = []string{fakeTurnEnv + "=" + mode}
			began, started := time.Now(), 0
			err := DesktopLauncher{silence: fakeSilence}.Run(t.Context(), spec, func(string) { started++ })
			if started != 1 {
				t.Errorf("started %d times", started)
			}
			return time.Since(began), err
		}
		t.Run(name+" beats", func(t *testing.T) {
			if took, err := run(t, "beats"); err != nil || took < fakeWork {
				t.Fatalf("a working turn ended after %v: %v", took, err)
			}
		})
		t.Run(name+" mute", func(t *testing.T) {
			if took, err := run(t, "mute"); !errors.Is(err, ErrTurnTimeout) || took > 30*time.Second {
				t.Fatalf("a silent turn ended after %v: %v", took, err)
			}
		})
	}
}
