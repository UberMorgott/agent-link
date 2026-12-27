package node

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// Gemini seats run the Antigravity CLI (agy), one headless process per turn:
// one NDJSON user message on stdin, one event per line on stdout. init names
// the conversation (later turns resume it), result ends the turn. agy has no
// desktop app: nothing opens, and its sessions are never launched for unread
// messages (DesktopLauncher.Direct).

const agyFullAccess = "--dangerously-skip-permissions"

// agyFailed begins the error of a turn whose result is not SUCCESS.
const agyFailed = "agy: turn "

// errAgyOpen: the seat's conversation is open in another agy process.
var errAgyOpen = errors.New("agy: the seat's conversation is open in another agy session")

// errAgyUnsure: whether it is cannot be told.
var errAgyUnsure = errors.New("agy: cannot tell whether the seat's conversation is open in another agy session")

// AgyArgs are the arguments of a headless turn of spec, with full permissions
// (the prompt goes on stdin). --no-server keeps the turn inside this process:
// attached to a shared server it would outlive a kill and miss spec.Env.
// logFile gets agy's log, the only place that names the model (agyModel).
func AgyArgs(spec LaunchSpec, logFile string) []string {
	args := []string{"--no-server", agyFullAccess, "--input-format", "stream-json", "--output-format", "stream-json", "--log-file", logFile}
	if spec.ResumeID != "" {
		args = append(args, "--conversation", spec.ResumeID)
	}
	return args
}

func runAgy(ctx context.Context, bin string, spec LaunchSpec, started func(string)) error {
	// Checked again: a person may have opened it since seatsDue.
	// The race that remains: agy takes the conversation's lock itself, a moment
	// after this check, and offers no way to take it only when it is free. A
	// person who opens the conversation in between gets a second writer, and one
	// of the two loses this turn.
	if spec.ResumeID != "" {
		if err := agyPresence(agyHome(), spec.ResumeID); err != nil {
			return err
		}
	}
	in, err := json.Marshal(map[string]any{"event": "user", "message": map[string]any{"role": "user", "content": spec.Prompt}})
	if err != nil {
		return err
	}
	logFile, err := os.CreateTemp("", "agentlink-agy-*.log")
	if err != nil {
		return err
	}
	_ = logFile.Close()
	defer func() { _ = os.Remove(logFile.Name()) }()
	cmd := exec.CommandContext(ctx, bin, AgyArgs(spec, logFile.Name())...) //nolint:gosec // G204: the agent's CLI, arguments built by AgyArgs
	cmd.Dir = spec.Folder
	cmd.Env = append(LaunchEnv(os.Environ()), spec.Env...)
	cmd.Stdin = bytes.NewReader(append(in, '\n'))
	var stderr tailBuffer
	cmd.Stderr = &stderr
	hideWindow(cmd)
	killTreeOnCancel(ctx, cmd)
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	ran := func() {
		if spec.Ran == nil {
			return
		}
		if model, effort := agyModel(logFile.Name()); model != "" {
			spec.Ran(model, effort)
		}
	}
	out := spec.heard(pipe)
	answer, err := readAgyStream(out, started, spec.Doing, ran)
	_, _ = io.Copy(io.Discard, out)
	werr := cmd.Wait()
	ran() // the last model the turn used
	// The exit code, not werr: a tool's leftover process holding stderr is no failure.
	if code := cmd.ProcessState.ExitCode(); err == nil && code != 0 {
		err = fmt.Errorf("agy: exit code %d after its result", code)
	}
	if err != nil {
		if werr != nil && stderr.Len() > 0 && !strings.HasPrefix(err.Error(), agyFailed) { // a result says why itself
			err = fmt.Errorf("%w: %s", err, stderr.String())
		}
		return err
	}
	if spec.Answer != nil {
		spec.Answer(answer)
	}
	return nil
}

// readAgyStream reads one turn's events and returns its final answer. started
// gets the conversation id of init; working is called at the turn's first
// step. Only status SUCCESS is a success; a tool agy denied does not change it.
func readAgyStream(r io.Reader, started func(string), doing func(string, int), working func()) (string, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	id, last, stepped := "", "", false
	for sc.Scan() {
		var ev struct {
			Event string `json:"event"`
			ID    string `json:"conversation_id"`
			Step  struct {
				ID    string `json:"conversation_id"`
				State string `json:"state"`
				Type  string `json:"step_type"`
				Tool  string `json:"tool_name"`
			} `json:"step_update"`
			Result struct {
				Status   string `json:"status"`
				Response string `json:"response"`
				Error    string `json:"error"`
				Reason   string `json:"finished_reason"`
			} `json:"result"`
		}
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			continue
		}
		switch ev.Event {
		case "init":
			if id == "" && validSessionID(ev.ID) {
				id = ev.ID
				started(id)
			}
		case "step_update":
			if ev.Step.ID != id { // a subagent's
				continue
			}
			if !stepped {
				stepped = true
				working()
			}
			kind := AgentThinking
			if ev.Step.Type == "tool" && ev.Step.State == "ACTIVE" {
				kind = ToolKind(ev.Step.Tool)
			}
			if doing != nil && kind != last {
				last = kind
				doing(kind, 0)
			}
		case "result":
			switch {
			case ev.Result.Status != "SUCCESS":
				why := ev.Result.Error
				if why == "" {
					why = ev.Result.Reason
				}
				return "", fmt.Errorf(agyFailed+"%s: %s", ev.Result.Status, trimMsg(why))
			case id == "":
				return "", errors.New("agy: no conversation started")
			}
			return ev.Result.Response, nil
		}
	}
	if err := sc.Err(); err != nil {
		return "", err
	}
	if id == "" {
		return "", errors.New("agy: no conversation started")
	}
	return "", errors.New("agy: ended without a result")
}

var (
	agyModelLine = regexp.MustCompile(`selected model override to backend: label="([^"]+)"`)
	agyEffort    = regexp.MustCompile(`(?i)^(.+?)(?: \((none|low|medium|high|xhigh|max)\)|-(none|low|medium|high|xhigh|max))$`)
)

// agyModel is the model, and its reasoning effort, agy last chose for its
// backend by its log ("Gemini Neon (High)"); empty when the log names none.
// shortcut: agy's stream names no model, so a log line of agy 1.6 is read; use
// the stream once it reports one.
func agyModel(logFile string) (model, effort string) {
	f, err := os.Open(logFile) //nolint:gosec // G304: the turn's own temporary log
	if err != nil {
		return "", ""
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for sc.Scan() {
		if m := agyModelLine.FindSubmatch(sc.Bytes()); m != nil {
			model = string(m[1])
		}
	}
	return splitAgyModel(model)
}

// splitAgyModel is the model and the reasoning effort of agy's name for both
// ("Gemini Neon (High)", in its hooks "gemini-4-neon-high").
func splitAgyModel(name string) (model, effort string) {
	if m := agyEffort.FindStringSubmatch(name); m != nil {
		return m[1], strings.ToLower(m[2] + m[3])
	}
	return name, ""
}

// agyHome is agy's data folder, "" when unknown.
func agyHome() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(h, ".gemini", "antigravity-cli")
}

// winLockViolation is Windows' ERROR_LOCK_VIOLATION: another process holds a
// lock on the part of the file read.
const winLockViolation = syscall.Errno(33)

// agyPresence tells whether an agy process has conversation id open: it keeps
// <home>/presence/<id>.lock locked meanwhile, and on Windows reading a file
// another process locked fails. nil: it is free; errAgyOpen: it is open;
// errAgyUnsure: any other trouble with that file, which says neither. Nothing is
// locked here.
// shortcut: Windows only (elsewhere locks are advisory), and only for an agy
// that keeps this presence file; else agyOccupied's file times remain.
func agyPresence(home, id string) error {
	if home == "" || !validSessionID(id) {
		return errAgyUnsure
	}
	f, err := os.Open(filepath.Clean(filepath.Join(home, "presence", id+".lock")))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: %w", errAgyUnsure, err)
	}
	defer func() { _ = f.Close() }()
	switch _, err = f.Read(make([]byte, 1)); {
	case err == nil || errors.Is(err, io.EOF):
		return nil
	case errors.Is(err, winLockViolation):
		return errAgyOpen
	}
	return fmt.Errorf("%w: %w", errAgyUnsure, err)
}

// agyOccupied is sessionOccupied for an agy conversation: not known to be free
// (agyPresence), or its database written since the node's last turn and within
// occupiedWithin.
func agyOccupied(home, id string, since, now time.Time) bool {
	if !validSessionID(id) {
		return false
	}
	if agyPresence(home, id) != nil {
		return true
	}
	for _, ext := range []string{".db", ".db-wal"} {
		info, err := os.Stat(filepath.Join(home, "conversations", id+ext))
		if err == nil && recentFile(info, now) && info.ModTime().After(since) {
			return true
		}
	}
	return false
}
