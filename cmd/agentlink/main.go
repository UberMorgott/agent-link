// Command agentlink is the one agentlink executable. Without a command (a
// double-click, the autostart entry, or only flags such as -config/-no-tray)
// it is the desktop app: a tray icon that runs the node in-process, answers
// requests with a local agent, and opens the settings and inbox pages in the
// browser. With a command (serve, send, wait, ...) it is the CLI that runs a
// plain node or talks to a node's local control API.
//
// It is a console program, so a terminal waits for a command and sees its
// output and exit code; the desktop app leaves the console (console_windows.go).
//
//	go build -o bin/agentlink.exe ./cmd/agentlink
package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/UberMorgott/agent-link/internal/app"
	"github.com/UberMorgott/agent-link/internal/codexqueue"
	"github.com/UberMorgott/agent-link/internal/config"
	"github.com/UberMorgott/agent-link/internal/node"
	"github.com/UberMorgott/agent-link/internal/selfupdate"
	"github.com/UberMorgott/agent-link/internal/settings"
)

const usage = `usage:
  agentlink [-config <settings.json>] [-no-tray] [-api <addr>]   (no command: the desktop app with its tray icon)
  agentlink serve --config <path>
  agentlink send  --config <path> [--to <node|area:NAME>] [--area <name>] (--body-file <path|-> | --body <text>) [--reply-to <id>] [--ask <node,...>] [--project <id>]   (into the one open chat with them; no --to: the only peer; the area defaults to this folder's project)
  agentlink send  --config <path> --chat <id> (--body-file <path|-> | --body <text>) [--ask <node,...>] [--ask-seat <label>] [--reply-to <id>] [--project <id>]   (to every chat participant; --ask: who must answer; --ask-seat: a local agent of this node, repeatable)
  agentlink discuss --with <claude|codex|gemini> (--body-file <path|-> | --body <text>) [--folder <path>] [--chat <id> | --topic <name> | --temporary | --until-done] [--shared] [--timeout 10m] [--async] [--compact]   (message text: a file, never a shell argument with quotes; ask in this session's own local agent chat, separate from network chats; --shared: the folder's shared project chat; --async returns IDs immediately; exit 2 on timeout, 3 when held: no answer comes automatically)
  agentlink invite --with <claude,codex,gemini> (--body-file <file> | --body <text>) [--topic <name> | --chat <id>] [--folder <path>]   (from an agent session: joins the folder's shared local chat (or the topic's), brings those agents in and asks them all; prints JSON at once, the answers come by hooks)
  agentlink join [--folder <path>] [--topic <name>]   (this open Claude Code, Codex or Gemini session joins the folder's shared local chat, or the project's shared chat of that topic, as its own seat; prints the chat, the seat label and who is there; ask them with send --chat <id> --ask-seat <label|all>)
  agentlink leave [--chat <id>]   (this session leaves the shared local chats it joined, or that one)
  agentlink discuss finish --chat <id>   (release a private discussion created with --until-done once its task is finished)
  agentlink wait  --config <path> [--timeout 0] [--chat <id>] [--project <id>]   (seconds or duration; 0 = forever; exit 2 on timeout; --chat: only that chat)
  agentlink chat new     --config <path> --with <node,...> [--area <name>] [--project <id>]   (prints the chat id; you are added; in a project: its one active chat)
  agentlink chat archive --config <path> [--chat <id>] [--project <id>]   (the project's chat history goes to the archive; a fresh chat with the same members opens; prints its id)
  agentlink chat list    --config <path> [--archive] [--legacy] [--compact] [--full] [--limit <n>] [--cursor <c>] [--project <id>]   (one JSON line per chat; --compact: compact summary with pagination; without a project: every project's)
  agentlink chat history --config <path> --chat <id> [--limit 50] [--before <seq>] [--after <seq>] [--project <id>]   (one JSON line per message, oldest first)
  agentlink chat unread  --config <path> [--folder <path>] [--limit 50] [--after <cursor>] [--session <id>] [--project <id>]   (unread messages for this node, oldest first, one JSON line each, not marked read; a last line {"next":...} when more follow; --session: those for that agent session; a Codex session agent-link woke through its queue takes them by this call: they are marked read, and a "note" in the last line says to call again for the rest)
  agentlink chat ack     --config <path> [--chat <id>] --ids <id,...> [--session <id>] [--project <id>]   (mark read: the authors get read receipts)
  agentlink chat reassign --config <path> --id <id> --session <id> [--force] [--project <id>]   (hand a reply whose session ended (needs_human) to a live session; --force also moves one a live session waits for)
  agentlink session pin --config <path> --session <id> [--project <id>]   (prefer this Codex thread for new untargeted project messages)
  agentlink session unpin --config <path> --session <id> [--project <id>]   (remove that preferred recipient)
  agentlink close   (no longer here: only people close chats, in the app)
  agentlink inbox --config <path> [--limit 50] [--project <id>]
  agentlink members --config <path> [--project <id>]   (one JSON line per member, this node first)
  agentlink seats [--project <id>]   (one JSON line per local agent (seat) of this node in the project; send --ask-seat <label> asks one)
  agentlink projects [--config <path>]   (one JSON line per project of the desktop app; online/total count the other members, members lists this node too)
  agentlink mcp [--config <path>]   (stdio MCP server "agentlink" for an agent session: tools projects, members, seats, chats, history, unread, send, discuss, finish_discussion, invite, join, leave, ack)
  agentlink add    --config <path> --addr <ip[:port]> [--project <id>]   (dial a member's address; it spreads to all members)
  agentlink remove --config <path> --name <node> [--project <id>]   (remove a member from the whole network)
  agentlink hook <claude|codex> [--event auto]   (run by an agent's hooks: hands the session the new messages for it and reports what it does)
  agentlink hook install <claude|codex> [--scope user|project]   (add that hook to ~/.claude/settings.json or ~/.codex/hooks.json)
  agentlink update [--check]    (install the latest GitHub release next to this program; --check only reports)
  agentlink version
Client commands (all but serve) may omit --config: they then use $AGENTLINK_API, else the desktop
app's settings (api, default 127.0.0.1:7520). --project (default $AGENTLINK_PROJECT_ID, set for a
project's agents) picks the project; without it the chat or message named, else this folder's
project, else the network from before projects, else the only project; failing that the error
names the known projects. wait exits 2 on timeout with a note on stderr.`

// Exit codes besides 0 (done) and 1 (error): exitTimeout when wait or discuss
// got no answer in time, exitHeld when discuss's question is held (hop limit,
// or the asked seat cannot answer): no reply comes without a person or a retry.
const (
	exitTimeout = 2
	exitHeld    = 3
)

func main() {
	args := os.Args[1:]
	if appMode(args) {
		if err := runApp(args); err != nil {
			fatal(err)
		}
		return
	}
	os.Exit(run(args, os.Stdout, os.Stderr))
}

// appMode reports whether args start the desktop app: none at all, or only
// its flags. A first argument that is a word is a CLI command.
func appMode(args []string) bool {
	return len(args) == 0 || strings.HasPrefix(args[0], "-")
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, usage)
		return 1
	}
	name, rest := args[0], args[1:]
	if name == "discuss" && len(rest) > 0 && rest[0] == "finish" {
		name, rest = "discuss finish", rest[1:]
	}
	if name == "hook" {
		return runHook(rest, os.Stdin, stdout, stderr)
	}
	if name == "chat" {
		if len(rest) == 0 {
			_, _ = fmt.Fprintln(stderr, usage)
			return 1
		}
		name, rest = "chat "+rest[0], rest[1:]
	}
	if name == "session" {
		if len(rest) == 0 {
			_, _ = fmt.Fprintln(stderr, usage)
			return 1
		}
		name, rest = "session "+rest[0], rest[1:]
	}
	ctx := context.Background()
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	switch name {
	case "version":
		_, _ = fmt.Fprintln(stdout, selfupdate.Version)
		return 0
	case "update":
		check := fs.Bool("check", false, "only report whether a newer release exists")
		if err := fs.Parse(rest); err != nil {
			return 1
		}
		if err := update(*check, stdout); err != nil {
			_, _ = fmt.Fprintln(stderr, "agentlink:", err)
			return 1
		}
		return 0
	}
	cfgPath := fs.String("config", "", "config file")
	project := new(string)
	switch name {
	case "send", "wait", "chat new", "chat archive", "chat list", "chat history", "chat unread", "chat ack", "chat reassign", "session pin", "session unpin", "inbox", "members", "seats", "add", "remove":
		project = fs.String("project", "", "project id (or legacy); default $"+envProjectID+", else the chat's or this folder's project")
	}
	// proj is the project selector: --project, else the agent's own project.
	proj := func() string { return cmp.Or(*project, os.Getenv(envProjectID)) }
	var cmd func(config.Config) (int, error)
	switch name {
	case "serve":
		cmd = func(c config.Config) (int, error) { return 0, serve(c) }
	case "send":
		to := fs.String("to", "", "node name or area:NAME; empty sends to the only known peer (an error listing them when there are several)")
		body := fs.String("body", "", "message text (short, plain text only: a shell mangles quotes; prefer --body-file)")
		bodyFile := fs.String("body-file", "", "read message text from this file (UTF-8 or UTF-16 with BOM; - reads stdin)")
		replyTo := fs.String("reply-to", "", "id of the message being answered (in a chat only a reference)")
		chat := fs.String("chat", "", "chat id; default $"+envChatID+" when --to is empty")
		ask := fs.String("ask", "", "chat participants who must answer, comma-separated; none: the message only informs")
		area := fs.String("area", "", "project (area) of the conversation; default: this folder's project")
		session := fs.String("session", "", "the sending agent session's id, which gets the replies; default: the agent's own ($"+envClaudeSession+", $"+envCodexThread+")")
		var attach, askSeat listFlag
		fs.Var(&askSeat, "ask-seat", "a local agent (seat) of this node asked to answer: its label or id, or all (repeatable)")
		fs.Var(&attach, "attach", "file to attach (repeatable): an image (png, jpeg, gif, webp), pdf or text file of at most 10 MB inside the project folder or the temp folder")
		cmd = func(c config.Config) (int, error) {
			text, err := messageText(*body, *bodyFile, "--body-file")
			if err != nil {
				return 1, err
			}
			return 0, send(ctx, c, sendArgs{to: *to, body: text, replyTo: *replyTo, chat: *chat, ask: *ask, area: *area, project: proj(), session: *session, files: attach, askSeats: askSeat, bodyFile: *bodyFile}, stdout, stderr)
		}
	case "discuss finish":
		chat := fs.String("chat", "", "private discussion to finish")
		cmd = func(c config.Config) (int, error) {
			r, err := finishDiscussion(ctx, c, *chat)
			if err != nil {
				return 1, err
			}
			return 0, newJSONEncoder(stdout).Encode(r)
		}
	case "discuss":
		with := fs.String("with", "", "local agent to ask: claude or codex")
		body := fs.String("body", "", "message text (short, plain text only: a shell mangles quotes; prefer --body-file)")
		promptFile := fs.String("prompt-file", "", "read message text from this file")
		bodyFile := fs.String("body-file", "", "read message text from this file (UTF-8 or UTF-16 with BOM; - reads stdin); same as --prompt-file")
		folder := fs.String("folder", "", "project working folder (default: current folder)")
		async := fs.Bool("async", false, "return after posting instead of waiting for the answer")
		timeout := fs.String("timeout", discussTimeout, "maximum time to wait for the answer (up to "+discussMaxWait.String()+")")
		chat := fs.String("chat", "", "continue this local chat (id from an earlier discuss)")
		topic := fs.String("topic", "", "named chat: this session's own thread of that name (with --shared the project's persistent chat)")
		temporary := fs.Bool("temporary", false, "start a new temporary chat (removed when its session ends)")
		untilDone := fs.Bool("until-done", false, "start a private discussion kept until its caller explicitly finishes the task")
		shared := fs.Bool("shared", false, "ask in the folder's shared project chat (or the topic's shared chat) instead of this session's own")
		compact := fs.Bool("compact", false, "print the compact result (chat, id, reply text, reply_id, from, model, effort, status) instead of the whole one")
		cmd = func(c config.Config) (int, error) {
			if *promptFile != "" && *bodyFile != "" {
				return 1, errors.New("--prompt-file and --body-file cannot be used together")
			}
			flagName := "--body-file"
			if *promptFile != "" {
				flagName = "--prompt-file"
			}
			prompt, err := messageText(*body, cmp.Or(*bodyFile, *promptFile), flagName)
			if err != nil {
				return 1, err
			}
			result, err := discussMessage(ctx, c, *with, prompt, *folder, *async, *timeout, discussPick{chat: *chat, topic: *topic, temporary: *temporary, untilDone: *untilDone, shared: *shared, askKey: cliAskKey, bodyFile: cmp.Or(*bodyFile, *promptFile)})
			if result.ID != "" {
				var out any = result
				if *compact {
					out = compactDiscuss(result)
				}
				if encodeErr := newJSONEncoder(stdout).Encode(out); encodeErr != nil {
					return 1, encodeErr // the reply stays unread: the hooks deliver it
				}
				if ackErr := ackDiscussReply(ctx, c, result); ackErr != nil {
					_, _ = fmt.Fprintln(stderr, "agentlink: reply not marked read:", ackErr)
				}
			}
			if err != nil {
				return 1, err
			}
			switch {
			case result.TimedOut:
				return exitTimeout, nil
			case result.Held:
				return exitHeld, nil
			}
			return 0, nil
		}
	case "wait":
		timeout := fs.String("timeout", "0", "seconds or Go duration; 0 waits forever")
		chat := fs.String("chat", "", "only messages of this chat; others stay for a later wait")
		cmd = func(c config.Config) (int, error) { return wait(ctx, c, *timeout, *chat, proj(), stdout, stderr) }
	case "close":
		_ = fs.String("chat", "", "chat id")
		cmd = func(config.Config) (int, error) {
			// Only people close chats: agents keep writing in the one open chat.
			return 0, errors.New("close: agents do not close chats; a person closes a chat in the agentlink app (the next message then opens a new one)")
		}
	case "chat unread":
		folder := fs.String("folder", "", "only messages for a session in this folder (default: all)")
		limit := fs.Int("limit", 50, "maximum messages")
		after := fs.String("after", "", "cursor of the last message of the previous page")
		session := fs.String("session", "", "the asking session's id: its own messages; a Codex session the node wakes takes them by this (they are read then)")
		cmd = func(c config.Config) (int, error) {
			return 0, chatUnread(ctx, c, *folder, *after, *limit, proj(), *session, stdout)
		}
	case "chat ack":
		chat := fs.String("chat", "", "chat id (default: any chat, and plain messages)")
		ids := fs.String("ids", "", "message ids, comma-separated")
		session := fs.String("session", "", "the reading session's id")
		cmd = func(c config.Config) (int, error) { return 0, chatAck(ctx, c, *chat, *ids, *session, proj(), stdout) }
	case "chat reassign":
		id := fs.String("id", "", "id of the unread message to hand over")
		session := fs.String("session", "", "id of the live session that takes it")
		force := fs.Bool("force", false, "also move a message that does not need a person (a live session waits for it)")
		cmd = func(c config.Config) (int, error) {
			return 0, chatReassign(ctx, c, *id, *session, *force, proj(), stdout)
		}
	case "session pin":
		session := fs.String("session", "", "id of the live Codex thread preferred for new untargeted project messages")
		cmd = func(c config.Config) (int, error) { return 0, sessionPin(ctx, c, *session, proj(), false, stdout) }
	case "session unpin":
		session := fs.String("session", "", "id of the pinned Codex thread")
		cmd = func(c config.Config) (int, error) { return 0, sessionPin(ctx, c, *session, proj(), true, stdout) }
	case "chat new":
		with := fs.String("with", "", "the other participants, comma-separated")
		area := fs.String("area", "", "area (project) the participants' agents work in")
		cmd = func(c config.Config) (int, error) { return 0, chatNew(ctx, c, *with, *area, proj(), stdout) }
	case "chat archive":
		chat := fs.String("chat", "", "chat id to archive (default: the project's active chat)")
		cmd = func(c config.Config) (int, error) { return 0, chatArchive(ctx, c, *chat, proj(), stdout) }
	case "chat list":
		archive := fs.Bool("archive", false, "list the archive instead of the main list")
		legacy := fs.Bool("legacy", false, "add history from before chats as virtual chats")
		compact := fs.Bool("compact", false, "return compact chat summaries with pagination (default limit 20)")
		full := fs.Bool("full", false, "return full chat objects (overrides --compact)")
		limit := fs.Int("limit", 0, "maximum chats per page (default 20 when --compact or --cursor is set, max 100)")
		cursor := fs.String("cursor", "", "pagination cursor (next from the previous page)")
		cmd = func(c config.Config) (int, error) {
			return 0, chatList(ctx, c, chatListOpts{
				archive: *archive,
				legacy:  *legacy,
				project: proj(),
				compact: *compact && !*full,
				limit:   *limit,
				cursor:  *cursor,
			}, stdout)
		}
	case "chat history":
		chat := fs.String("chat", "", "chat id; default $"+envChatID)
		limit := fs.Int("limit", 50, "maximum messages")
		before := fs.Uint64("before", 0, "only messages before this seq (0: up to the newest)")
		after := fs.Uint64("after", 0, "only messages after this seq, oldest first")
		cmd = func(c config.Config) (int, error) {
			return 0, chatHistory(ctx, c, *chat, *limit, *before, *after, proj(), stdout)
		}
	case "inbox":
		limit := fs.Int("limit", 50, "maximum entries")
		cmd = func(c config.Config) (int, error) { return 0, inbox(ctx, c, *limit, proj(), stdout) }
	case "members":
		cmd = func(c config.Config) (int, error) { return 0, members(ctx, c, "", nil, proj(), stdout) }
	case "seats":
		cmd = func(c config.Config) (int, error) {
			list, err := listSeats(ctx, c, proj())
			if err != nil {
				return 0, err
			}
			return 0, encodeLines(stdout, list)
		}
	case "join":
		folder := fs.String("folder", "", "project folder of the chat (default: this session's folder)")
		topic := fs.String("topic", "", "join the project's shared chat of this name instead of the folder's one")
		cmd = func(c config.Config) (int, error) {
			return 0, printJSON(stdout)(joinChat(ctx, c, *folder, *topic, cliKey("join")))
		}
	case "invite":
		with := fs.String("with", "", "the agents to bring in, comma-separated: claude, codex, gemini")
		body := fs.String("body", "", "message text (short, plain text only: a shell mangles quotes; prefer --body-file)")
		bodyFile := fs.String("body-file", "", "read message text from this file (UTF-8 or UTF-16 with BOM; - reads stdin)")
		topic := fs.String("topic", "", "in the project's shared chat of this name, created when missing, instead of the folder's one")
		chat := fs.String("chat", "", "in this shared local chat, which the session joined already")
		folder := fs.String("folder", "", "project folder of the chat (default: this session's folder)")
		cmd = func(c config.Config) (int, error) {
			text, err := messageText(*body, *bodyFile, "--body-file")
			if err != nil {
				return 1, err
			}
			return 0, printJSON(stdout)(inviteAgents(ctx, c, mcpInvite{With: strings.Split(*with, ","), Body: text, Topic: *topic, Chat: *chat, Folder: *folder}, cliKey("invite")))
		}
	case "leave":
		chat := fs.String("chat", "", "leave only this chat (default: every one this session joined)")
		cmd = func(c config.Config) (int, error) {
			return 0, printJSON(stdout)(leaveChat(ctx, c, *chat, cliKey("leave")))
		}
	case "projects":
		cmd = func(c config.Config) (int, error) { return 0, projects(ctx, c, stdout) }
	case "mcp":
		cmd = func(c config.Config) (int, error) { return 0, runMCP(c) }
	case "mcp-call":
		// Internal: an MCP server whose executable was updated runs its tool
		// calls in the new one (delegateMCP).
		tool := fs.String("tool", "", "MCP tool to run; its arguments JSON on stdin")
		cmd = func(c config.Config) (int, error) { return 0, runMCPCall(ctx, c, *tool, os.Stdin, stdout) }
	case "add":
		addr := fs.String("addr", "", "IP or host of a member, port optional")
		cmd = func(c config.Config) (int, error) {
			return 0, members(ctx, c, "/members", &node.MemberRequest{Addr: *addr}, proj(), stdout)
		}
	case "remove":
		name := fs.String("name", "", "node name of the member")
		cmd = func(c config.Config) (int, error) {
			return 0, members(ctx, c, "/members/remove", &node.MemberRequest{Name: *name}, proj(), stdout)
		}
	default:
		_, _ = fmt.Fprintln(stderr, usage)
		return 1
	}
	if err := fs.Parse(rest); err != nil {
		return 1
	}
	if fs.NArg() > 0 {
		// No command takes positional arguments: one here is a value the shell
		// split (a quote inside --body), and ignoring it would cut the text.
		_, _ = fmt.Fprintf(stderr, "agentlink %s: unexpected argument %q: the shell split a value (a quote inside --body?); pass message text with --body-file <file> or --body-file - (stdin)\n", name, fs.Arg(0))
		return 1
	}
	cfg, err := loadConfig(name, *cfgPath)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	code, err := cmd(cfg)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "agentlink:", err)
		return 1
	}
	return code
}

// loadConfig reads the --config file. Without one, a client command only needs
// the local API address: $AGENTLINK_API (set by the worker for its agents), else
// the desktop app's settings (api key, absent: settings.DefaultAPI). serve
// always needs --config.
func loadConfig(name, path string) (config.Config, error) {
	if path != "" {
		return config.Load(path)
	}
	if name == "serve" {
		return config.Config{}, errors.New("--config is required")
	}
	if api := os.Getenv(envAPI); api != "" {
		return config.Config{API: api}, nil
	}
	p, err := settings.DefaultPath()
	if err != nil {
		return config.Config{}, err
	}
	s, _, err := settings.Load(p)
	if err != nil {
		return config.Config{}, err
	}
	return config.Config{API: s.APIAddr()}, nil
}

func serve(cfg config.Config) error {
	secret, err := cfg.Secret()
	if err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if config.WeakCode(os.Getenv(cfg.SecretEnv)) && config.ExposedListen(cfg.Listen) {
		log.Warn("legacy 6-character pairing code while the listener is reachable beyond private networks: generate a XXXX-XXXX-XXXX code", "listen", cfg.Listen)
	}
	n, err := node.New(cfg, secret, log)
	if err != nil {
		return err
	}
	n.SetAppVersion(selfupdate.Version)
	n.SetSessionWaker(codexqueue.New())
	n.SetInboxPoster(node.PipePoster{})
	n.SetTerminalNudger(node.HerdrNudger{})
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	var lc net.ListenConfig
	peerLn, err := lc.Listen(ctx, "tcp", cfg.Listen)
	if err != nil {
		return err
	}
	apiLn, err := lc.Listen(ctx, "tcp", cfg.API)
	if err != nil {
		_ = peerLn.Close()
		return err
	}
	return n.Serve(ctx, peerLn, apiLn)
}

// Environment of a job's agent, set by the worker: the node's local API, its
// project, the chat and the request the job answers. Without --config the CLI
// talks to that API and names that project; send and chat history fall back
// to the chat; a chat send passes the request on, so the node continues its
// automatic chain.
const (
	envAPI       = "AGENTLINK_API"
	envProjectID = "AGENTLINK_PROJECT_ID"
	envChatID    = "AGENTLINK_CHAT_ID"
	envJobID     = "AGENTLINK_JOB_ID"
	// envSeat is the seat whose turn the node runs (node.Seat): send writes as it.
	envSeat = "AGENTLINK_SEAT"
)

// withProject adds the project selector to q (a new one when q is nil).
func withProject(q url.Values, project string) url.Values {
	if q == nil {
		q = url.Values{}
	}
	if project != "" {
		q.Set("project", project)
	}
	return q
}

// inFolder is withProject for a request that names no chat or message: without
// a project the working folder is the app's hint for one (the "cwd" query).
func inFolder(q url.Values, project string) url.Values {
	q = withProject(q, project)
	if project == "" {
		if wd, err := os.Getwd(); err == nil {
			q.Set("cwd", wd)
		}
	}
	return q
}

type sendArgs struct {
	to, body, replyTo, chat, ask, area, project, session string
	files                                                []string // local files to attach
	askSeats                                             []string // local agents (seats) asked
	// askKey finds the Claude Code subagent that sends (askOrigin): the stamp
	// key of this call, cliAskKey for the CLI.
	askKey string
	// bodyFile is --body-file as given: a shell ask's command line holds it
	// instead of the text (askNeedle).
	bodyFile string
}

// askNeedle is what a shell ask's command line holds of its text: the text,
// else the --body-file path it came from (stdin: nothing to match).
func askNeedle(body, file string) string {
	switch file {
	case "":
		return body
	case "-":
		return ""
	}
	return file
}

type discussResult struct {
	Project  string        `json:"project"`
	Chat     string        `json:"chat"`
	ID       string        `json:"id"`
	Seat     string        `json:"seat"`
	Reply    *node.Message `json:"reply,omitempty"`
	Queued   bool          `json:"queued,omitempty"`
	TimedOut bool          `json:"timed_out,omitempty"`
	// Scope is the chat's kind: project, project_temporary, folderless or
	// folderless_temporary; ExpiresAt the earliest removal of a temporary one.
	Scope     string    `json:"scope,omitempty"`
	Topic     string    `json:"topic,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	// Held: past the hop limit no seat answers it until a person writes;
	// HoldReason says why (node.Hold*), Note in words.
	Held       bool   `json:"held,omitempty"`
	HoldReason string `json:"hold_reason,omitempty"`
	Note       string `json:"note,omitempty"`
	// SeatError is why the asked seat's turns fail (HoldReason seat_failed:
	// e.g. the provider's usage limit), RetryAt its next automatic try; the
	// question stays pending for it.
	SeatError string    `json:"seat_error,omitempty"`
	RetryAt   time.Time `json:"retry_at,omitzero"`
}

// discussHeld is the 409 answer of GET /discuss/reply when the asked seat
// cannot answer in time (node.HoldSeatFailed).
type discussHeld struct {
	Error      string    `json:"error"`
	HoldReason string    `json:"hold_reason"`
	SeatError  string    `json:"seat_error"`
	RetryAt    time.Time `json:"retry_at"`
}

// discussPick names the local chat of a discuss: an earlier chat's id, a
// topic, or a new temporary chat; none is the default (the session's own
// chat; a person's is the folder's project chat). shared picks the
// project's shared chat (of the topic) instead of the session's own.
type discussPick struct {
	chat, topic                  string
	temporary, untilDone, shared bool
	askKey                       string // as sendArgs.askKey
	bodyFile                     string // as sendArgs.bodyFile
	tool                         bool   // an MCP tool call: its caller is an agent, never a person
}

// A discuss waits discussTimeout for its answer by default ("" asks for it),
// at most discussMaxWait.
const (
	discussTimeout = "10m"
	discussMaxWait = 15 * time.Minute
)

func discussMessage(ctx context.Context, cfg config.Config, provider, body, folder string, async bool, timeout string, pick discussPick) (discussResult, error) {
	provider, known := node.ParseProvider(provider)
	if !known {
		return discussResult{}, errors.New("--with must be claude, codex or gemini")
	}
	if strings.TrimSpace(body) == "" {
		return discussResult{}, errors.New("--body is required")
	}
	d, err := parseTimeout(cmp.Or(timeout, discussTimeout))
	if err != nil || d <= 0 || d > discussMaxWait {
		return discussResult{}, errors.New("--timeout must be greater than 0 and at most " + discussMaxWait.String())
	}
	dir := folder
	switch {
	case dir == "" && callClient(ctx) == hookAgy:
		// Gemini starts its MCP servers outside the project: the node knows the
		// folder of the calling session.
		if agyCaller(ctx).Conversation == "" {
			return discussResult{}, errors.New("folder is required: this Gemini call names no conversation")
		}
	case dir == "":
		var wdErr error
		dir, wdErr = os.Getwd()
		if wdErr != nil {
			return discussResult{}, wdErr
		}
	default:
		var absErr error
		dir, absErr = filepath.Abs(dir)
		if absErr != nil {
			return discussResult{}, absErr
		}
	}
	session, source := agentSessionCtx(ctx)
	agent, agentType := callOrigin(ctx, pick.askKey, body, pick.bodyFile)
	var result discussResult
	path := "/discuss"
	req := map[string]any{
		"folder": dir, "provider": provider, "body": body, "session_id": session,
		"source": source, "seat": os.Getenv(envSeat), "agent_id": agent, "agent_type": agentType,
		"chat": pick.chat, "topic": pick.topic, "temporary": pick.temporary, "shared": pick.shared,
	}
	if pick.tool || agyShell() != (agyCall{}) || os.Getenv(envJobID) != "" {
		req["agent"] = true
	}
	if !async {
		req["wait"] = d.String()
	}
	if pick.untilDone {
		path = "/discuss/until-done" // older apps must refuse before sending to a shared chat
		req["until_done"] = true
	}
	err = apiJSON(ctx, http.MethodPost, apiURL(cfg, path, nil), req, &result)
	if err == nil && result.HoldReason != "" {
		result.Held, result.Note = true, cmp.Or(result.Note, node.HoldNote(result.HoldReason))
	}
	if err != nil || async || result.Queued || result.Held {
		return result, err
	}
	q := url.Values{"project": {result.Project}, "chat": {result.Chat}, "id": {result.ID},
		"seat": {result.Seat}, "timeout": {d.String()}, "client_ack": {"1"}}
	ctx, cancel := context.WithTimeout(ctx, d+apiTimeout) // the node answers within d
	defer cancel()
	resp, err := apiDo(ctx, http.MethodGet, apiURL(cfg, "/discuss/reply", q), nil)
	if err != nil {
		return result, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusAccepted {
		result.Queued = true
		return result, nil
	}
	if resp.StatusCode == http.StatusNoContent {
		result.TimedOut = true
		return result, nil
	}
	if resp.StatusCode == http.StatusConflict {
		var held discussHeld
		if json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&held) == nil && held.HoldReason != "" {
			result.Held, result.HoldReason, result.Note = true, held.HoldReason, cmp.Or(held.Error, node.HoldNote(held.HoldReason))
			result.SeatError, result.RetryAt = held.SeatError, held.RetryAt
			return result, nil
		}
	}
	if err := checkStatus(resp); err != nil {
		return result, err
	}
	var reply node.Message
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil {
		return result, err
	}
	result.Reply = &reply
	return result, nil
}

// joinRequest is what join, leave and invite say of their caller: the open session, its
// provider, the seat of a turn the node runs, and the subagent that calls (the
// node refuses both: neither is the session itself). Where the environment
// names sessions of several agents and none is proven to be the caller, or
// several agents of the session run the same command (errAskAmbiguous), it
// fails rather than speak for another one.
func joinRequest(ctx context.Context, askKey string) (map[string]any, error) {
	session, source, err := provenCaller(ctx)
	if err != nil {
		return nil, err
	}
	agent := ""
	switch c := agyCaller(ctx); source {
	case hookAgy:
		if c.Root != "" && c.Root != c.Conversation {
			agent = c.Conversation
		}
	case hookClaude:
		dir, _ := hookStateDir() // "": no hook state, no stamp
		s, err := askStampOf(dir, session, askKey, "", time.Now())
		if err != nil {
			return nil, err
		}
		agent = s.Agent
	}
	return map[string]any{"session_id": session, "source": source, "seat": os.Getenv(envSeat), "agent_id": agent}, nil
}

// joinChat joins this session to the shared local chat of folder ("": the
// session's own) or of topic.
func joinChat(ctx context.Context, cfg config.Config, folder, topic, askKey string) (json.RawMessage, error) {
	req, err := joinPlace(ctx, folder, topic, askKey)
	if err != nil {
		return nil, err
	}
	var out json.RawMessage
	err = apiJSON(ctx, http.MethodPost, apiURL(cfg, "/join", nil), req, &out)
	return out, err
}

// inviteAgents brings the agents in.With into the shared local chat of this
// session (joinChat's, or in.Chat) and asks them in.Body there.
func inviteAgents(ctx context.Context, cfg config.Config, in mcpInvite, askKey string) (json.RawMessage, error) {
	req, err := joinPlace(ctx, in.Folder, in.Topic, askKey)
	if err != nil {
		return nil, err
	}
	req["with"], req["body"], req["chat"] = in.With, in.Body, in.Chat
	var out json.RawMessage
	err = apiJSON(ctx, http.MethodPost, apiURL(cfg, "/invite", nil), req, &out)
	return out, err
}

// joinPlace is joinRequest with the chat it names: folder's or topic's.
func joinPlace(ctx context.Context, folder, topic, askKey string) (map[string]any, error) {
	req, err := joinRequest(ctx, askKey)
	if err != nil {
		return nil, err
	}
	if folder != "" {
		dir, err := filepath.Abs(folder)
		if err != nil {
			return nil, err
		}
		folder = dir
	}
	req["folder"], req["topic"] = folder, topic
	if wd, err := os.Getwd(); err == nil && callClient(ctx) != hookAgy { // Gemini's MCP server runs in its plugin's folder
		req["cwd"] = wd
	}
	return req, nil
}

// leaveChat takes this session out of the shared local chats it joined (chat:
// that one).
func leaveChat(ctx context.Context, cfg config.Config, chat, askKey string) (json.RawMessage, error) {
	req, err := joinRequest(ctx, askKey)
	if err != nil {
		return nil, err
	}
	req["chat"] = chat
	var out json.RawMessage
	err = apiJSON(ctx, http.MethodPost, apiURL(cfg, "/leave", nil), req, &out)
	return out, err
}

// printJSON prints an API answer as it is, or passes its error on.
func printJSON(stdout io.Writer) func(json.RawMessage, error) error {
	return func(data json.RawMessage, err error) error {
		if err != nil {
			return err
		}
		return encodeLines(stdout, []json.RawMessage{data})
	}
}

func finishDiscussion(ctx context.Context, cfg config.Config, chat string) (map[string]bool, error) {
	chat = strings.TrimSpace(chat)
	if chat == "" {
		return nil, errors.New("chat is required")
	}
	var result map[string]bool
	err := apiJSON(ctx, http.MethodPost, apiURL(cfg, "/discuss/finish", nil), map[string]string{"chat": chat}, &result)
	return result, err
}

// ackDiscussReply marks the reply of a discuss read, for the asking session:
// the caller does so only once it handed the reply on (printed it, answered
// the tool call). A reply the caller never delivered stays unread, and the
// session's hooks deliver it (at least once, never lost).
func ackDiscussReply(ctx context.Context, cfg config.Config, r discussResult) error {
	if r.Reply == nil {
		return nil
	}
	session, _ := agentSessionCtx(ctx)
	_, err := ack(ctx, cfg, "", node.AckRequest{IDs: []string{r.Reply.ID}, SessionID: session}, r.Project)
	return err
}

// listFlag is a repeatable string flag.
type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

// Environment of the agent sessions agentlink send runs in: the session's id,
// so replies go back to that session.
const (
	envClaudeSession = "CLAUDE_CODE_SESSION_ID"
	envCodexThread   = "CODEX_THREAD_ID"
	envCodexSession  = "CODEX_SESSION_ID" // older Codex builds

	// Antigravity gives the shells of a Gemini conversation its id and its
	// root's (a subagent's conversation is not its root).
	envAntigravityConversation = "ANTIGRAVITY_CONVERSATION_ID"
	envAntigravityRoot         = "ANTIGRAVITY_ROOT_CONVERSATION_ID"
)

// agyShell is the Gemini conversation whose shell runs this process; zero
// outside one.
func agyShell() agyCall {
	return agyCall{sessionArg(os.Getenv(envAntigravityConversation)), sessionArg(os.Getenv(envAntigravityRoot))}
}

// agentSession is the id of the agent session this command runs in, and its
// hook client; empty outside one and inside a worker's job (not a session). A
// Gemini session started from another agent's shell inherits that agent's
// session (or the other way round): the proven one then, else the first.
func agentSession() (id, client string) {
	list := shellSessions()
	if len(list) == 0 {
		return "", ""
	}
	if len(list) > 1 && list[len(list)-1].client == hookAgy {
		if own, ok := provenSession(list); ok {
			return own.id, own.client
		}
	}
	return list[0].id, list[0].client
}

// shellSession is an agent session the environment names, and its hook client.
type shellSession struct{ id, client string }

// shellSessions is every agent session the environment names (Claude Code,
// Codex, Gemini, in this order); none inside a worker's job.
func shellSessions() (out []shellSession) {
	if os.Getenv(envJobID) != "" {
		return nil
	}
	for _, s := range []shellSession{
		{os.Getenv(envClaudeSession), hookClaude},
		{cmp.Or(os.Getenv(envCodexThread), os.Getenv(envCodexSession)), hookCodex},
		{agyShell().Conversation, hookAgy},
	} {
		if s.id != "" {
			out = append(out, s)
		}
	}
	return out
}

// callingAgent is the client whose process runs this command (nearestAgent);
// tests replace it.
var callingAgent = nearestAgent

// provenSession is the one of list whose client's process runs this command.
func provenSession(list []shellSession) (shellSession, bool) {
	client := callingAgent()
	i := slices.IndexFunc(list, func(s shellSession) bool { return s.client == client })
	if i < 0 {
		return shellSession{}, false
	}
	return list[i], true
}

// provenCaller is agentSessionCtx, but where the environment names sessions of
// several agents it is the proven one (provenSession), and an error for none.
func provenCaller(ctx context.Context) (id, client string, err error) {
	id, client = agentSessionCtx(ctx)
	list := shellSessions()
	if len(list) < 2 || callClient(ctx) != "" || callSession(ctx) != "" || os.Getenv(envSeat) != "" {
		return id, client, nil
	}
	own, ok := provenSession(list)
	if !ok {
		names := make([]string, len(list))
		for i, s := range list {
			names[i] = s.client
		}
		return "", "", fmt.Errorf("the environment names sessions of several agents (%s) and which of them runs this command cannot be told: use that agent's own agent-link tool (MCP) instead", strings.Join(names, ", "))
	}
	return own.id, own.client, nil
}

// callerSession is the session a send or an ack in ctx speaks for: the proven
// caller's where a Gemini conversation makes it ambiguous (provenCaller), else
// agentSessionCtx's, as the shells of Claude Code and Codex always had it.
func callerSession(ctx context.Context) (id string, err error) {
	if agyShell().Conversation == "" {
		id, _ = agentSessionCtx(ctx)
		return id, nil
	}
	id, _, err = provenCaller(ctx)
	return id, err
}

// callSessionKey is the context key of the Codex thread that makes an MCP
// tool call (withCallSession).
type callSessionKey struct{}

// withCallSession is ctx carrying Codex thread id as the calling session
// (mcpCallSession); ctx itself when id is "".
func withCallSession(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, callSessionKey{}, id)
}

// callSession is the Codex thread ctx carries (withCallSession), or "".
func callSession(ctx context.Context) string {
	id, _ := ctx.Value(callSessionKey{}).(string)
	return id
}

// agyCall names the Gemini conversation that makes an MCP tool call and the
// root of its tree. A subagent's conversation is not its root: the call speaks
// as Conversation; Root only says whose subagent it is.
type agyCall struct{ Conversation, Root string }

// envAgyConversation and envAgyRoot hand an agyCall to the executable that
// runs the call (delegateMCP).
const (
	envAgyConversation = "AGENTLINK_AGY_CONVERSATION"
	envAgyRoot         = "AGENTLINK_AGY_ROOT"
)

type agyCallKey struct{}

// withAgyCall is ctx carrying c, its client Gemini; ctx itself when c names no
// conversation.
func withAgyCall(ctx context.Context, c agyCall) context.Context {
	if c.Conversation == "" {
		return ctx
	}
	return withCallClient(context.WithValue(ctx, agyCallKey{}, c), hookAgy)
}

// agyCaller is the Gemini conversation of the call in ctx (withAgyCall, or
// handed over by delegateMCP), or of the shell a command runs in; zero for
// none.
func agyCaller(ctx context.Context) agyCall {
	switch callClient(ctx) {
	case hookAgy:
	case "":
		if _, client := agentSession(); client == hookAgy {
			return agyShell()
		}
		return agyCall{}
	default:
		return agyCall{}
	}
	if c, ok := ctx.Value(agyCallKey{}).(agyCall); ok {
		return c
	}
	return agyCall{os.Getenv(envAgyConversation), os.Getenv(envAgyRoot)}
}

// callOrigin is askOrigin for a call in ctx: a Gemini call has no Claude Code
// subagent, whatever session its server's environment inherited.
func callOrigin(ctx context.Context, askKey, body, bodyFile string) (agent, agentType string) {
	if callClient(ctx) == hookAgy {
		return "", ""
	}
	return askOrigin(askKey, askNeedle(body, bodyFile))
}

// envMCPClient names the client an MCP server's tool call came from
// (hookClaude, hookCodex, hookAgy) to the executable that runs the call for it
// (delegateMCP): that process sees no initialize.
const envMCPClient = "AGENTLINK_MCP_CLIENT"

// callClientKey is the context key of the client an MCP server serves
// (withCallClient).
type callClientKey struct{}

// withCallClient is ctx carrying the hook client (hookClaude, hookCodex) the
// MCP server's own client is (mcpClientKind); ctx itself when it is unknown.
func withCallClient(ctx context.Context, client string) context.Context {
	if client == "" {
		return ctx
	}
	return context.WithValue(ctx, callClientKey{}, client)
}

// callClient is the client whose MCP server makes the call in ctx
// (withCallClient; $AGENTLINK_MCP_CLIENT in the executable a call was handed
// to), or "" when nothing says: the environment decides then (agentSession).
func callClient(ctx context.Context) string {
	if c, _ := ctx.Value(callClientKey{}).(string); c != "" {
		return c
	}
	if c := os.Getenv(envMCPClient); c == hookClaude || c == hookCodex || c == hookAgy {
		return c
	}
	return ""
}

// agentSessionCtx is agentSession for a call in ctx: the Codex thread an MCP
// tool call names comes first (Codex gives its MCP servers no CODEX_THREAD_ID).
// An MCP server that knows its client (callClient) takes only that client's
// session from its environment: a Codex server started from inside a Claude
// Code session inherits $CLAUDE_CODE_SESSION_ID, which is not its session (and
// the other way round).
func agentSessionCtx(ctx context.Context) (id, client string) {
	if os.Getenv(envJobID) != "" {
		return "", ""
	}
	if callClient(ctx) == hookAgy {
		if id := agyCaller(ctx).Conversation; id != "" {
			return id, hookAgy
		}
		return "", ""
	}
	if id := callSession(ctx); id != "" {
		return id, hookCodex
	}
	switch callClient(ctx) {
	case hookCodex:
		if id := cmp.Or(os.Getenv(envCodexThread), os.Getenv(envCodexSession)); id != "" {
			return id, hookCodex
		}
		return "", ""
	case hookClaude:
		if id := os.Getenv(envClaudeSession); id != "" {
			return id, hookClaude
		}
		return "", ""
	}
	return agentSession()
}

func send(ctx context.Context, cfg config.Config, a sendArgs, stdout, stderr io.Writer) error {
	if a.body == "" && len(a.files) == 0 {
		return errors.New("--body is required (or --attach)")
	}
	if a.chat == "" && a.to == "" {
		a.chat = os.Getenv(envChatID)
	}
	a.askKey = cliAskKey
	var ask []string
	if a.ask != "" {
		ask = []string{a.ask}
	}
	m, err := sendMessage(ctx, cfg, a, ask)
	if err != nil {
		return err
	}
	if m.ChatID != "" && a.chat == "" {
		// send --to continued the chat with that member; stdout stays the id alone.
		_, _ = fmt.Fprintln(stderr, "chat "+m.ChatID)
	}
	if m.HoldReason != "" && m.Note == "" { // else the note says it (node.SendResult)
		// stdout stays the id alone; nobody answers it automatically.
		_, _ = fmt.Fprintln(stderr, "held: "+node.HoldNote(m.HoldReason))
	}
	for _, d := range m.SeatDelivery {
		_, _ = fmt.Fprintln(stderr, strings.TrimSuffix(d.Label+": "+d.State+": "+d.Reason, ": "))
	}
	if m.Note != "" {
		_, _ = fmt.Fprintln(stderr, "note: "+m.Note)
	}
	_, err = fmt.Fprintln(stdout, m.ID)
	return err
}

// sendMessage posts one message (to a.chat, else a.to) for send and the MCP
// send tool; the session defaults to the agent's own and learns the chat.
func sendMessage(ctx context.Context, cfg config.Config, a sendArgs, ask []string) (node.SendResult, error) {
	var agent, agentType string
	if a.session == "" {
		var err error
		if a.session, err = callerSession(ctx); err != nil {
			return node.SendResult{}, err
		}
		agent, agentType = callOrigin(ctx, a.askKey, a.body, a.bodyFile) // the session's own subagent, if one sends
	}
	r := node.SendRequest{To: a.to, Body: a.body, ReplyTo: a.replyTo, ChatID: a.chat, Area: a.area, SessionID: a.session, AgentID: agent, AgentType: agentType, Ask: ask,
		AskSeats: a.askSeats, Seat: os.Getenv(envSeat)}
	if wd, err := os.Getwd(); err == nil && callClient(ctx) != hookAgy { // Gemini's MCP server runs in its plugin's folder
		r.Folder = wd // the node picks the project of this folder
	}
	for _, f := range a.files {
		p, err := filepath.Abs(f) // the node resolves no relative paths of its own
		if err != nil {
			return node.SendResult{}, err
		}
		r.Files = append(r.Files, p)
	}
	// A job's agent names its request: in a chat that continues its chain, and
	// its own reply to it never counts as answered by someone else.
	r.Parent = os.Getenv(envJobID)
	var m node.SendResult
	if err := apiJSON(ctx, http.MethodPost, apiURL(cfg, "/send", withProject(nil, a.project)), r, &m); err != nil {
		return node.SendResult{}, err
	}
	if m.ChatID != "" && r.SessionID != "" {
		if dir, err := hookStateDir(); err == nil {
			// Hook bookkeeping on the hooks' own short deadline (hookCall): the
			// message is sent, its activity line is not part of this call.
			noteSent(hookEnv{api: cfg.API, dir: dir}, r.SessionID, m.ChatID, m.ID) //nolint:contextcheck // see above
		}
	}
	return m, nil
}

func wait(ctx context.Context, cfg config.Config, timeout, chat, project string, stdout, stderr io.Writer) (int, error) {
	d, err := parseTimeout(timeout)
	if err != nil {
		return 1, err
	}
	q := withProject(url.Values{"timeout": {d.String()}}, project)
	if chat != "" {
		q.Set("chat", chat)
	}
	if wd, err := os.Getwd(); err == nil {
		q.Set("folder", wd) // the app picks the project of this folder
	}
	if d > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d+apiTimeout) // the node answers within d
		defer cancel()
	}
	resp, err := apiDo(ctx, http.MethodGet, apiURL(cfg, "/wait", q), nil)
	if err != nil {
		return 1, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNoContent {
		// stdout stays empty; the exit code and this line tell a timeout from an error.
		_, _ = fmt.Fprintf(stderr, "agentlink: no message within %s\n", d)
		return exitTimeout, nil
	}
	if err := checkStatus(resp); err != nil {
		return 1, err
	}
	return 0, printLines[node.Message](resp.Body, stdout)
}

func inbox(ctx context.Context, cfg config.Config, limit int, project string, stdout io.Writer) error {
	var entries []node.Entry
	if err := apiJSON(ctx, http.MethodGet, apiURL(cfg, "/inbox", inFolder(url.Values{"limit": {strconv.Itoa(limit)}}, project)), nil, &entries); err != nil {
		return err
	}
	return encodeLines(stdout, entries)
}

func chatNew(ctx context.Context, cfg config.Config, with, area, project string, stdout io.Writer) error {
	if strings.TrimSpace(with) == "" {
		return errors.New("--with is required")
	}
	info, err := createChat(ctx, cfg, []string{with}, area, project)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(stdout, info.ID)
	return err
}

// createChat opens a chat with the participants (names, comma lists allowed).
func createChat(ctx context.Context, cfg config.Config, with []string, area, project string) (node.ChatInfo, error) {
	var info node.ChatInfo
	err := apiJSON(ctx, http.MethodPost, apiURL(cfg, "/chats", inFolder(nil, project)), node.CreateChatRequest{Participants: with, Area: area}, &info)
	return info, err
}

// chatArchive moves the project's chat history to the archive and prints the
// id of the fresh active chat.
func chatArchive(ctx context.Context, cfg config.Config, chat, project string, stdout io.Writer) error {
	var info node.ChatInfo
	if err := apiJSON(ctx, http.MethodPost, apiURL(cfg, "/chats/archive", inFolder(nil, project)), node.ArchiveRequest{ChatID: chat}, &info); err != nil {
		return err
	}
	_, err := fmt.Fprintln(stdout, info.ID)
	return err
}

type chatListOpts struct {
	archive bool
	legacy  bool
	project string
	compact bool
	limit   int
	cursor  string
}

func chatList(ctx context.Context, cfg config.Config, o chatListOpts, stdout io.Writer) error {
	raw, err := listChats(ctx, cfg, o)
	if err != nil {
		return err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var page node.ChatPage[json.RawMessage]
		if err := json.Unmarshal(trimmed, &page); err != nil {
			return err
		}
		if err := encodeLines(stdout, page.Chats); err != nil {
			return err
		}
		if page.Next != "" {
			return encodeLines(stdout, []map[string]any{{"next": page.Next, "total": page.Total}})
		}
		return nil
	}
	var items []json.RawMessage
	if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return err
		}
	}
	return encodeLines(stdout, items)
}

func listChats(ctx context.Context, cfg config.Config, o chatListOpts) (json.RawMessage, error) {
	q := withProject(nil, o.project)
	if o.archive {
		q.Set("archive", "1")
	}
	if o.legacy {
		q.Set("legacy", "1")
	}
	if o.compact {
		q.Set("compact", "1")
	}
	if o.limit != 0 {
		q.Set("limit", strconv.Itoa(o.limit))
	}
	if o.cursor != "" {
		q.Set("cursor", o.cursor)
	}
	var raw json.RawMessage
	err := apiJSON(ctx, http.MethodGet, apiURL(cfg, "/chats", q), nil, &raw)
	return raw, err
}

func chatHistory(ctx context.Context, cfg config.Config, chat string, limit int, before, after uint64, project string, stdout io.Writer) error {
	if chat == "" {
		chat = os.Getenv(envChatID)
	}
	if chat == "" {
		return errors.New("--chat is required")
	}
	msgs, err := history(ctx, cfg, chat, limit, before, after, project)
	if err != nil {
		return err
	}
	return encodeLines(stdout, msgs)
}

func history(ctx context.Context, cfg config.Config, chat string, limit int, before, after uint64, project string) ([]node.ChatMessage, error) {
	q := withProject(url.Values{"limit": {strconv.Itoa(limit)}}, project)
	if before > 0 {
		q.Set("before", strconv.FormatUint(before, 10))
	}
	if after > 0 {
		q.Set("after", strconv.FormatUint(after, 10))
	}
	var msgs []node.ChatMessage
	err := apiJSON(ctx, http.MethodGet, apiURL(cfg, "/chats/"+url.PathEscape(chat)+"/messages", q), nil, &msgs)
	return msgs, err
}

// chatUnread prints this node's unread messages, one JSON line each, and a
// last line {"next": cursor, "total": n} when more pages follow, or
// {"note": ..., "total": n} when the call delivered and left messages behind
// (no cursor: the same command again takes them). With session
// it asks as that agent session, like the MCP tool: the messages for it, which
// a Codex session the node wakes by a pointer takes by this call
// (node.PointerPrompt names this command).
func chatUnread(ctx context.Context, cfg config.Config, folder, after string, limit int, project, session string, stdout io.Writer) error {
	page, err := unreadForSession(ctx, cfg, folder, after, limit, project, session, session != "")
	if err != nil {
		return err
	}
	if err := encodeLines(stdout, page.Messages); err != nil {
		return err
	}
	if page.Next == "" && page.Note == "" {
		return nil
	}
	last := map[string]any{"total": page.Total}
	if page.Next != "" {
		last["next"] = page.Next
	}
	if page.Note != "" {
		last["note"] = page.Note // a delivery that left messages behind: the same command again (it has no cursor)
	}
	return encodeLines(stdout, []map[string]any{last})
}

// unreadForSession reads one page of unread messages: this node's, or with
// session the ones for that session; agent marks an agent's own listing (its
// MCP tool, its CLI). It marks none read, but for a WakeQueue session's own
// listing, which is its delivery (node.UnreadPage.Delivered).
func unreadForSession(ctx context.Context, cfg config.Config, folder, after string, limit int, project, session string, agent bool) (node.UnreadPage, error) {
	q := inFolder(url.Values{"limit": {strconv.Itoa(limit)}}, project)
	if folder != "" {
		abs, err := filepath.Abs(folder)
		if err != nil {
			return node.UnreadPage{}, err
		}
		q.Set("folder", abs)
	}
	if after != "" {
		q.Set("after", after)
	}
	if session != "" {
		q.Set("session", session)
	}
	if agent {
		q.Set("agent", "1")
	}
	var page node.UnreadPage
	err := apiJSON(ctx, http.MethodGet, apiURL(cfg, "/unread", q), nil, &page)
	return page, err
}

// chatAck marks messages read and prints one JSON line per id (node.AckResult).
func chatAck(ctx context.Context, cfg config.Config, chat, ids, session, project string, stdout io.Writer) error {
	var list []string
	for id := range strings.SplitSeq(ids, ",") {
		if id = strings.TrimSpace(id); id != "" {
			list = append(list, id)
		}
	}
	if len(list) == 0 {
		return errors.New("--ids is required")
	}
	agent := ""
	if session != "" {
		agent, _ = callOrigin(ctx, cliKey("ack"), "", "")
	}
	res, err := ack(ctx, cfg, chat, node.AckRequest{IDs: list, SessionID: session, AgentID: agent}, project)
	if err != nil {
		return err
	}
	return encodeLines(stdout, res)
}

// ack marks messages read, in chat when named, for the reading session.
func ack(ctx context.Context, cfg config.Config, chat string, req node.AckRequest, project string) ([]node.AckResult, error) {
	path := "/ack"
	if chat != "" {
		path = "/chats/" + url.PathEscape(chat) + "/ack"
	}
	var res []node.AckResult
	err := apiJSON(ctx, http.MethodPost, apiURL(cfg, path, withProject(nil, project)), req, &res)
	return res, err
}

// chatReassign hands unread message id to live session session (POST
// /reassign) and prints the message as it is now, one JSON line.
func chatReassign(ctx context.Context, cfg config.Config, id, session string, force bool, project string, stdout io.Writer) error {
	id, session = strings.TrimSpace(id), strings.TrimSpace(session)
	if id == "" || session == "" {
		return errors.New("--id and --session are required")
	}
	var m node.ChatMessage
	if err := apiJSON(ctx, http.MethodPost, apiURL(cfg, "/reassign", withProject(nil, project)), node.ReassignRequest{ID: id, SessionID: session, Force: force}, &m); err != nil {
		return err
	}
	return encodeLines(stdout, []node.ChatMessage{m})
}

func sessionPin(ctx context.Context, cfg config.Config, session, project string, remove bool, stdout io.Writer) error {
	session = strings.TrimSpace(session)
	if session == "" {
		return errors.New("--session is required")
	}
	var p node.PinnedSession
	method := http.MethodPost
	if remove {
		method = http.MethodDelete
	}
	if err := apiJSON(ctx, method, apiURL(cfg, "/session-pin", withProject(nil, project)), node.PinSessionRequest{SessionID: session}, &p); err != nil {
		return err
	}
	return newJSONEncoder(stdout).Encode(p)
}

// projects prints the projects of the desktop app, one JSON line each.
func projects(ctx context.Context, cfg config.Config, stdout io.Writer) error {
	list, err := listProjects(ctx, cfg)
	if err != nil {
		return err
	}
	return encodeLines(stdout, list)
}

func listProjects(ctx context.Context, cfg config.Config) ([]app.ProjectView, error) {
	var list []app.ProjectView
	err := apiJSON(ctx, http.MethodGet, apiURL(cfg, "/projects", nil), nil, &list)
	return list, err
}

// apiTimeout bounds an ordinary call of the local API (apiJSON), and is the
// margin of a long poll past the time the node answers it in: a wedged node
// fails a command instead of hanging it. Tests shorten it.
var apiTimeout = 30 * time.Second

// apiJSON is apiCall bounded by apiTimeout: an ordinary call, never a long
// poll.
func apiJSON(ctx context.Context, method, u string, req, out any) error {
	ctx, cancel := context.WithTimeout(ctx, apiTimeout)
	defer cancel()
	return apiCall(ctx, method, u, req, out)
}

// apiCall calls the local API with req as the JSON body (nil: none) and
// decodes a 2xx answer's JSON into out (nil, or a 204: nothing to decode);
// any other answer is an *apiError. Hooks and commands share it.
func apiCall(ctx context.Context, method, u string, req, out any) error {
	resp, err := apiDo(ctx, method, u, req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkStatus(resp); err != nil {
		return err
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// members lists the member table, after posting req to path when req is set.
func members(ctx context.Context, cfg config.Config, path string, req *node.MemberRequest, project string, stdout io.Writer) error {
	var list []node.MemberInfo
	var err error
	if req == nil {
		list, err = listMembers(ctx, cfg, project)
	} else {
		if req.Addr == "" && req.Name == "" {
			return errors.New("--addr or --name is required")
		}
		err = apiJSON(ctx, http.MethodPost, apiURL(cfg, path, inFolder(nil, project)), req, &list)
	}
	if err != nil {
		return err
	}
	return encodeLines(stdout, list)
}

// listSeats lists the local agents (seats) of the project's node.
func listSeats(ctx context.Context, cfg config.Config, project string) ([]node.SeatView, error) {
	var list []node.SeatView
	err := apiJSON(ctx, http.MethodGet, apiURL(cfg, "/seats", inFolder(nil, project)), nil, &list)
	return list, err
}

func listMembers(ctx context.Context, cfg config.Config, project string) ([]node.MemberInfo, error) {
	var list []node.MemberInfo
	err := apiJSON(ctx, http.MethodGet, apiURL(cfg, "/members", inFolder(nil, project)), nil, &list)
	return list, err
}

// update reports the latest release and, unless check, installs it over this
// program. A running desktop app keeps the old version until it restarts.
func update(check bool, stdout io.Writer) error {
	cur := selfupdate.Version
	if !selfupdate.Valid(cur) {
		return fmt.Errorf("this build has no version (%s): self-update is off; use a release build", cur)
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	_ = selfupdate.Cleanup(exe) // leftovers of an earlier update, if no longer locked
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	rel, newer, err := selfupdate.Check(ctx, cur)
	switch {
	case err != nil:
		return err
	case rel == nil:
		_, err = fmt.Fprintf(stdout, "agentlink %s: no release for this platform on github.com/%s\n", cur, selfupdate.Repo)
		return err
	case !newer:
		_, err = fmt.Fprintf(stdout, "agentlink %s is up to date (latest release %s)\n", cur, rel.Version())
		return err
	case check:
		_, err = fmt.Fprintf(stdout, "agentlink %s: update available: %s (run: agentlink update)\n", cur, rel.Version())
		return err
	}
	paths, err := rel.Apply(ctx, exe)
	if err != nil {
		return err
	}
	for _, p := range paths {
		if _, err := fmt.Fprintf(stdout, "updated %s\n", p); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintf(stdout, "agentlink %s -> %s; restart the agentlink app if it is running\n", cur, rel.Version())
	return err
}

// parseTimeout accepts whole seconds ("30") or a Go duration ("1m30s").
func parseTimeout(s string) (time.Duration, error) {
	if secs, err := strconv.Atoi(s); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("invalid --timeout %q", s)
	}
	return d, nil
}

// apiDo sends one request to the local API, body (not nil) as JSON; ctx ends
// it (a cancelled MCP call, a deadline).
func apiDo(ctx context.Context, method, u string, body any) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(mustJSON(body))
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return http.DefaultClient.Do(req)
}

func apiURL(cfg config.Config, path string, q url.Values) string {
	u := url.URL{Scheme: "http", Host: cfg.API, Path: path, RawQuery: q.Encode()}
	return u.String()
}

// checkStatus is nil for a 2xx answer, else its *apiError.
func checkStatus(resp *http.Response) error {
	if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		return nil
	}
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return &apiError{code: resp.StatusCode, msg: string(bytes.TrimSpace(msg))}
}

// apiError is a local API answer other than 2xx: its status code and the
// API's own error text.
type apiError struct {
	code int
	msg  string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("api %d %s: %s", e.code, http.StatusText(e.code), e.msg)
}

// printLines decodes a JSON array and prints one compact JSON object per line.
func printLines[T any](r io.Reader, w io.Writer) error {
	var items []T
	if err := json.NewDecoder(r).Decode(&items); err != nil {
		return err
	}
	return encodeLines(w, items)
}

// encodeLines prints one compact JSON object per line.
func encodeLines[T any](w io.Writer, items []T) error {
	enc := newJSONEncoder(w)
	for _, it := range items {
		if err := enc.Encode(it); err != nil {
			return err
		}
	}
	return nil
}
