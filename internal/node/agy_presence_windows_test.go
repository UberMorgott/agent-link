package node

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// lockPresence opens conversation id's presence file so that nobody else can
// (a sharing violation): whether agy has the conversation open is unknown.
func lockPresence(t *testing.T, id string) (release func()) {
	t.Helper()
	path := filepath.Join(agyHome(), "presence", id+".lock")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.OPEN_ALWAYS, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	return func() { _ = windows.CloseHandle(h) }
}

// A conversation whose presence cannot be told is not resumed: the message
// waits, saying why, and is answered once it is known to be free.
func TestAgyUnknownPresenceWaits(t *testing.T) {
	spec := agySpec(t, "ok")
	a := newProjectNodeAt(t, "morgott", newTestProject(t), t.TempDir(), listen(t), nil)
	a.SetFolders(spec.Folder, nil)
	a.SetLauncher(DesktopLauncher{ProgramPath: func(string) string { return os.Args[0] }}, ProviderClaude)
	a.wakeEvery = time.Hour
	a.SetSeatEnv(spec.Env)
	a.start(t)
	if _, err := a.AddSeat(SeatRequest{Provider: ProviderAgy}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "setup turn", func() bool {
		s := seatByLabel(t, a, "Gemini")
		return s.SessionID == "conv-new" && s.Status != SeatRunning && !s.LastTurn.IsZero()
	})
	release := lockPresence(t, "conv-new")
	resume := spec
	resume.ResumeID = "conv-new"
	if err := (DesktopLauncher{}).Run(t.Context(), resume, func(string) { t.Error("resumed") }); err == nil {
		t.Error("a turn ran in a conversation that may be open")
	}
	chat, _ := a.NewProjectChat(nil)
	id := mustAsk(t, a, chat.ID, "Gemini")
	a.seatsDue(t.Context(), time.Now())
	if d := seatDeliveries(t, a, chat.ID, id)["Gemini"]; d.State != SeatDeliveryQueued || !strings.Contains(d.Reason, "не удалось проверить") {
		t.Errorf("delivery %+v", d)
	}
	release()
	a.seatsDue(t.Context(), time.Now())
	eventually(t, "the answer", func() bool { return len(replies(t, a, chat.ID, id)) == 1 })
}

// In doubt nothing is typed into a session's terminal and the session stays.
func TestNudgeUnknownPresence(t *testing.T) {
	agySpec(t, "ok") // its own home
	defer lockPresence(t, "conv")()
	dir, f := t.TempDir(), &fakeNudger{}
	n := nudgeNode(t, dir, f, nil)
	s := joinLive(t, n, ProviderAgy, "conv", dir)
	registerAgyIdle(t, n, dir, "t2k")
	chat, _ := n.NewProjectChat(nil)
	id := mustAsk(t, n, chat.ID, s.ID)
	n.nudgeIdle(t.Context())
	eventually(t, "the refusal", func() bool {
		return strings.Contains(seatDeliveries(t, n, chat.ID, id)["Gemini"].Reason, "не удалось проверить")
	})
	if _, live := n.SessionLive("conv"); !live || f.count() != 0 {
		t.Fatalf("live %v, typed %q", live, f.calls)
	}
}
