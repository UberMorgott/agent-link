package node

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Codex Desktop excludes exec sessions from the sidebar. Once created, a
// seat can resume the same session through app-server on subsequent turns.
func runCodexSeat(ctx context.Context, bin string, spec LaunchSpec, started func(string)) (string, error) {
	args := append(CodexMCPArgs(SelfExe(), spec.Env),
		"exec", "--json", "--skip-git-repo-check", "--dangerously-bypass-approvals-and-sandbox", "-")
	if set := tomlEnv(spec.Env, ""); set != "" {
		args = append([]string{"-c", "shell_environment_policy.set=" + set}, args...)
	}
	cmd := exec.CommandContext(ctx, bin, args...) //nolint:gosec // G204: the configured Codex CLI
	cmd.Dir = spec.Folder
	cmd.Env = append(LaunchEnv(os.Environ()), spec.Env...)
	cmd.Env = append(cmd.Env, "CODEX_INTERNAL_ORIGINATOR_OVERRIDE=agentlink")
	prompt := spec.Prompt
	if spec.SeatIntro != "" {
		prompt = spec.SeatIntro + "\n\n" + prompt
	}
	var id string
	err := runCodexProcess(ctx, cmd, func(r io.Reader, w io.WriteCloser) error {
		if _, err := io.WriteString(w, prompt); err != nil {
			return err
		}
		if err := w.Close(); err != nil {
			return err
		}
		var err error
		id, err = readCodexSeat(spec.heard(r), spec, started)
		return err
	})
	if id != "" && (spec.Ran != nil || spec.Turn != nil) {
		home := agentHome("CODEX_HOME", ".codex")
		for _, entry := range spec.Env {
			if value, ok := strings.CutPrefix(entry, "CODEX_HOME="); ok {
				home = value
			}
		}
		awaitCodexSeatTurn(home, id, func(turn, model, effort string) {
			if spec.Turn != nil {
				spec.Turn(id, turn)
			}
			if err == nil && spec.Ran != nil {
				spec.Ran(model, effort)
			}
		})
	}
	return id, err
}

// awaitCodexSeatTurn is reportCodexSeatTurn for new session id, whose rollout may
// not be there, or readable, at once: a turn left without its id keeps the thread
// from deletion for good.
func awaitCodexSeatTurn(home, id string, ran func(turn, model, effort string)) {
	for range 10 {
		if reportCodexSeatTurn(codexRollout(home, id), ran) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// Exec's progress stream names neither the turn nor its model settings; the
// first turn writes them to the session rollout before the CLI exits. It reports
// whether they are there.
func reportCodexSeatTurn(path string, ran func(turn, model, effort string)) bool {
	if path == "" {
		return false
	}
	f, err := os.Open(path) //nolint:gosec // the session rollout under the configured Codex home
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 64*1024*1024)
	for sc.Scan() {
		var entry struct {
			Type    string `json:"type"`
			Payload struct {
				Turn   string `json:"turn_id"`
				Model  string `json:"model"`
				Effort string `json:"effort"`
			} `json:"payload"`
		}
		if json.Unmarshal(sc.Bytes(), &entry) == nil && entry.Type == "turn_context" && entry.Payload.Model != "" {
			ran(entry.Payload.Turn, entry.Payload.Model, entry.Payload.Effort)
			return true
		}
	}
	return false
}

func readCodexSeat(r io.Reader, spec LaunchSpec, started func(string)) (string, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 64*1024*1024)
	var id, last, answer string
	seenTurn := false
	var answerIsFinal bool
	for sc.Scan() {
		var ev struct {
			Type     string `json:"type"`
			ThreadID string `json:"thread_id"`
			Item     struct {
				Type   string `json:"type"`
				Text   string `json:"text"`
				Phase  string `json:"phase"`
				Server string `json:"server"`
				Tool   string `json:"tool"`
			} `json:"item"`
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			continue
		}
		switch ev.Type {
		case "thread.started":
			if id == "" && validSessionID(ev.ThreadID) {
				id = ev.ThreadID
			}
		case "turn.started":
			if id != "" && !seenTurn {
				seenTurn = true
				started(id)
			}
		case "item.started", "item.completed":
			if ev.Type == "item.completed" && ev.Item.Type == "agent_message" {
				if ev.Item.Phase == "final_answer" || ev.Item.Phase == "" && !answerIsFinal {
					answer, answerIsFinal = ev.Item.Text, ev.Item.Phase == "final_answer"
				}
			}
			kind := AgentThinking
			if ev.Type == "item.started" {
				switch ev.Item.Type {
				case "command_execution":
					kind = AgentCommand
				case "file_change":
					kind = AgentEditing
				case "web_search":
					kind = AgentReading
				case "mcp_tool_call":
					if ev.Item.Tool == "discuss" && strings.Contains(ev.Item.Server, "agentlink") {
						kind = AgentWaiting
					}
				}
			}
			if spec.Doing != nil && kind != last {
				spec.Doing(kind, 0)
				last = kind
			}
		case "turn.completed":
			if !seenTurn {
				return id, errors.New("codex exec: turn completed without a started session")
			}
			if spec.Answer != nil {
				spec.Answer(answer)
			}
			return id, nil
		case "turn.failed":
			return id, fmt.Errorf("codex exec: %s", trimMsg(ev.Error.Message))
		}
	}
	if err := sc.Err(); err != nil {
		return id, err
	}
	return id, errors.New("codex exec: ended without a completed turn")
}
