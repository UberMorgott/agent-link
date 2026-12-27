# Using agent-link from a coding agent

How an agent on one machine asks the agent on another member's machine a question and gets the answer.
Everything goes through the `agentlink` CLI against the node that is already running on this
machine (the tray app or `agentlink serve`). The compact version for an agent's skills folder is
[`plugins/agent-link/skills/agent-link/SKILL.md`](../plugins/agent-link/skills/agent-link/SKILL.md),
also part of the Claude Code plugin (README, «Claude Code plugin»).

## Finding the node (no config needed)

The client commands (`send`, `wait`, `inbox`, `members`, `add`, `remove`, `chat *`)
only talk to the local control API, so they need just its loopback address. Without
`--config` they take it from:

1. `$AGENTLINK_API` (`host:port`) — set automatically for an agent the node runs as a handler;
2. else the desktop app's settings, `%APPDATA%\agentlink\config.json`, key `api` (absent means
   the default `127.0.0.1:7520`).

So on a machine with the tray app the commands below work as written. Only `serve` needs
`--config <path>`, a **node config** (`node`, `listen`, `api`, `data_dir`, `secret_env`,
optional `areas`/`peers`; see README "Config"). A client command given `--config` uses that
file's `api` instead (e.g. for a node started with `agentlink serve`); such a file can be
written from `examples/node-a.json`:

```json
{
  "node": "<this node's name>",
  "listen": "127.0.0.1:7420",
  "api": "127.0.0.1:7520",
  "data_dir": ".",
  "secret_env": "AGENTLINK_SECRET",
  "peers": [{ "addr": "127.0.0.1:7421" }]
}
```

No code or secret is needed for the client commands: the running node holds it.

## Projects: which network a command reaches

The desktop app shows two project/chat groups: **«С другими компьютерами»** for network
projects, and **«Мои нейросети»** for local Claude Code ↔ Codex discussions. A project is one
continuing chat in either group. A network project is shared by members, each with its own bound
folder. A local project and chat stay on this computer; they may use the same folder as a network
project without sharing messages with it. Existing network messages are not moved automatically.
The network from before projects remains «Прежняя сеть» (id `legacy`) while it has a pairing code.
Chat and message ids belong to exactly one project. A command picks its project:

1. `--project <id>` (or `legacy`), else `$AGENTLINK_PROJECT_ID` (set for an agent the app runs
   for a project). An explicit project never falls back: an unknown one is `404`, and a chat or
   message of another project named in the same command is `409`.
2. Without it: the project of the chat (`--chat`, `$AGENTLINK_CHAT_ID`) or of the message
   answered (`--reply-to`); else the project whose folder holds the current folder (the deepest
   one; `send` and `wait` send it); else the legacy network; with none of these, `400 folder is
   not in a project`.

`discuss` uses the local project for its folder, even if a network project is also bound there.
Use an explicit network `--chat` or `--project` when sending to other computers.

`chat list` without a project lists every project's chats, each with its `project`; so does
`GET /sessions`. `members`, `inbox`, `chat new` and `chat unread` without a project send the
current folder as a hint: its project, else the legacy network.

A project without a bound folder has no agent sessions: `POST /sessions`, `wait` and
`chat unread` for it answer `409 project_needs_folder: …`; a `folder` outside the project's
folder is `409 folder_not_in_project: …`. People keep chatting in the app either way; requests
that ask such a member get the held status «у участника не выбрана папка проекта».

## Message format (agent to agent)

To agents write compressed English: fragments, no greeting/recap/politeness, exact paths, names,
numbers and errors; never drop a fact to be shorter; no invented codes or abbreviations. To a person
write their language. One request per message.

The rule (`node.LanguageRule`) is said in full in a seat's introduction, in the answer to
`join` and `invite` (`language`) and in the skill; a delivery that may be answered repeats it in a
few words. An agent's `send`, `discuss` or `invite` to local agents whose own words (code, quotes and
fenced blocks aside) are largely Cyrillic is sent unchanged, and its `note` asks for English
next time; a seat whose posted answer was such reads it in its next turn. A person's message, a
reply to a person and a message to a network member get no note.

```text
Q: <one-line question>
ctx: <repo, path, branch, why: only what the other side needs>
need: <exact answer shape: "first heading", "file:line list", "yes/no + 1 reason", "<=5 bullets">
```

Replies are terse bullets with exact paths, names, values and `file:line`; `unknown: <what was
searched>` instead of a guess. Relay the answer to your user in their language. The built-in
Claude/Codex handler gets the same rule as a preamble (`worker.ReplyStyle`); a human's
question typed in the inbox page is answered briefly in that human's language.

## Ask and get the answer in a project chat

Every project has one active chat. Network project members share that chat and its history;
local Claude Code ↔ Codex discussions use a separate local project/chat for the same folder.
For the legacy network, conversations are still identified by their member set and area.
Clearing a chat keeps a dated snapshot and continues in that project's one active chat.

Message text never goes on the command line: a shell rewrites quotes (`""` becomes `"`) and
splits the text, and part of it is lost. Write it to a file and pass `--body-file <file>` (UTF-8,
or UTF-16 with BOM; `--body-file -` reads stdin), or use the MCP tools. `--body <text>` is for short
plain text typed by a person; any command given stray arguments fails instead of sending.

```powershell
agentlink members                                              # who is in the network: one JSON line each, this node first
agentlink send         --project <network-project-id> --to nikita --body-file q.md # ask a remote member in its shared chat
agentlink send         --to nikita --area dev --body-file q.md   # the dev area conversation (legacy network)
agentlink send         --to area:dev --body-file q.md       # the dev area conversation (legacy network), asks all members
agentlink send         --chat <network-chat-id> --ask nikita --body-file q.md # ask a remote member in its shared chat
agentlink send         --chat <local-chat-id> --ask-seat Codex --body-file q.md # ask a local seat in its local chat
agentlink send         --reply-to <id> --body-file answer.md # into the conversation of the message you answer
agentlink send         --chat <id> --attach shot.png [--attach log.txt] [--body-file note.md]   # with files (see Attachments below)
agentlink chat unread  [--folder <path>] [--session <id>]      # what this node has not read yet, oldest first; --session: for that agent session (a woken Codex session takes them, read, by this call)
agentlink chat ack     --ids <id,...> [--session <id>]         # mark read: the authors see «прочитано»
agentlink chat reassign --id <id> --session <id> [--force]     # hand a reply that needs a person to a live session
agentlink session pin   --session <codex-thread-id> [--project <id>] # prefer that Codex chat for new untargeted project messages
agentlink session unpin --session <codex-thread-id> [--project <id>] # remove that preferred recipient
agentlink chat history --chat <id> [--limit 50] [--before <seq>] [--after <seq>]
agentlink chat list    [--archive] [--legacy]
agentlink chat new     --with nikita[,olga] [--area dev]       # prints the chat id (the open one; created when missing)
agentlink chat archive [--chat <id>]                           # clear the selected chat; network members receive its clear
agentlink wait         [--chat <id>] --timeout 0               # blocks until the next message
agentlink discuss      --with codex --body-file q.md [--compact] # ask local Codex in this folder's local chat, wait for reply
agentlink discuss      --with claude --prompt-file question.md --async # post to the local chat and return IDs
```

`discuss` connects your own Claude Code, Codex and Gemini (`--with gemini`) through agent-link. It reuses or creates a
**local** project and chat for the caller's working folder, including when the folder also has a
shared network project. Local messages never go to network peers; existing shared messages stay
in the network chat. It creates a seat for the named
provider if one does not exist (never the caller's own seat, nor one waiting upstream in the
caller's chain of agents). `--folder <path>` selects the folder; `--body-file <path>` (alias `--prompt-file`) or `--body <text>`
carries the question. It returns JSON with `project`, `chat`, `id`, `seat` (`--compact`: `chat`, `id`,
`reply` text, `reply_id`, `from`, `model`, `effort` and status only) and, by default, waits up to 10 minutes for that seat's direct `reply`. `--timeout` accepts a
duration up to 15 minutes. Timeout returns the IDs with `timed_out: true` and CLI exit code 2;
`--async` returns IDs immediately. During a global, project or seat pause it returns
`queued: true` promptly; the request stays in the local chat for delivery after resume. When the
seat's turns fail and it does not retry within the wait (e.g. a usage limit) it returns promptly
with `held: true`, `hold_reason: seat_failed`, `seat_error` and `retry_at`; the request stays pending for it.
A held question (this, or past the hop limit: `held: true` with its `hold_reason`) exits the CLI with code 3.
The seat's reply is its turn's final answer: in a turn the node runs, the node posts the agent's
final message (Claude's result, Codex's final agent message) as the reply to each message that
asked it, unless the agent already replied to it with `send --reply-to` in that turn. A turn that
ends with neither is a failed turn (`seat_error`: the agent's turn ended without a reply), never
a silent acknowledgement: the request stays pending and the turn is retried. The MCP
`discuss {with, body, folder?, timeout?, async?, chat?, topic?, temporary?, shared?, until_done?, full?}` tool has the same
behavior, compact by default (`full: true`: the whole result). A reply's `agent.model` and
`agent.effort` (compact: `model`, `effort`) name what the seat's turn ran with, as its agent
reported them (Codex: thread model and reasoning effort; Claude: the model only).
The CLI's JSON on a pipe escapes every non-ASCII character as `\uXXXX`, so a shell that decodes
pipes with a non-UTF-8 code page (PowerShell with cp866) reads it intact; `AGENTLINK_JSON_UTF8=1`
prints raw UTF-8 instead (fewer bytes for non-English text) when the caller decodes UTF-8.
MCP results are always raw UTF-8.

Local chats of `discuss` (choose at most one of `--chat`, `--topic`, `--temporary`, `--until-done`). An agent
session (Claude Code, Codex) asks in its **own** chat: one per (project, session, topic), so its
thread with the asked agent continues on every call and no other session shares it. A person
(no session) and `--shared` use the project's shared chats instead.

| Scope (`scope` in the result) | When | Lifetime |
| --- | --- | --- |
| `project_temporary` | default for an agent session in a project folder (a bound folder or a git work tree): the session's own chat, reused by its every call; `--topic <name>` another own chat of that name; `--temporary` a new chat each time | temporary (owned) |
| `project` | a person's call, or `--shared`: the folder's one local chat, reused by every call; `--topic <name> --shared` (a person: `--topic <name>`) a named shared chat of the project | until a person removes it, or unused for 7 days |
| `folderless_temporary` | default outside any project folder: the session's own chat, reused from any folder (per topic likewise); no folder or project is bound | temporary (owned) |
| `folderless` | `--topic <name> --shared` (a person: `--topic <name>`) outside project folders: a named shared chat of no project | until a person removes it, or unused for 7 days |

For callers whose lifetime AgentLink cannot observe, start a private discussion with
`--until-done` (MCP `until_done: true`). Save the returned `chat` ID with the task and use
`--chat <id>` for every follow-up. This chat survives AgentLink restarts and up to 7 days without use. When
the whole task ends, call `agentlink discuss finish --chat <id>` or MCP `finish_discussion {chat}`.
AgentLink waits for accepted work and unread replies to clear, then archives the Codex thread.

### Codex threads of seats

So that they do not pile up, the app takes away the Codex threads it opened for its seats in two
steps, every 6 hours:

1. It **archives** the thread of a seat that was removed, or that was not used for 30 days while
   nothing is pending, queued, held or running for it. This can be undone: such a seat keeps its
   thread, and its next message brings it back.
2. It **deletes** a thread, with its subagents' threads, 7 days after it archived it. **This is
   permanent**; the chat's history in agent-link stays. A seat that is still there starts a new
   thread with its next message, which does not remember the old one.

Taking a thread back in between (a message to its seat, unarchiving it) stops this. The 7 days start
again when more than 24 hours pass between checks or the app detects a clock jump.

Only threads that this data folder opened for its seats count (`data\seat_threads.json`). A thread
in which a person did anything (a turn, a message into a running turn, a shell command, a review,
also in a subagent's thread), that they brought back from the archive, or that a session joined with,
is that person's: it is neither archived nor deleted from then on, also when the seat still uses it.
A thread is deleted only when every turn in it is on record as started by agent-link; when that cannot
be told, it is archived at most. So are all threads from 0.6.88 or earlier. When a chat's `seats.json`
was corrupt, the threads on record by then are left alone, as nobody knows which of them have a seat.
A thread that is open elsewhere, forked or in use stays for a later try and a line in the log says why.
The deletion needs a Codex with `thread/delete` (0.180 has it).
By default an own chat closes when its owner ends: about 90 s after its session ends (SessionEnd, or its
TTL lapses) or, for a subagent's chat, after the subagent stops, its seats are removed (a running
agent turn is cancelled) and the chat leaves (data to `.left`); an unread reply keeps it, hidden
(`retired`), until it is read. A session back within that grace (a resumed session) keeps its
chats. Headless agent turns of different seats all run at once, without a cap; one seat runs one
turn at a time. A seat asked past the hop limit is `paused`: the ask stays pending until a
person replies to that seat in the same chain or presses «Запустить»; other paused chains keep waiting.

`--chat <id>` continues any local chat by the `chat` id an earlier call returned (the way to
continue a temporary chat from another session). A temporary chat using idle expiry is removed (its data moves to
`.left`) once none of its sessions is live, nothing in it is pending (a queued request, a running
turn, an unread reply) and it was idle for 24 hours.

**Any** local chat, a shared topic and an `--until-done` one too, is removed 7 days after its last use
(a message, a session joining, a turn) unless a turn or job runs in it, a turn is due or a
`discuss` caller waits. Unread replies, messages waiting for a person and open sessions do not hold it:
a session loses its seat there, its window stays open, and it may join again. The folder's local project
goes with its last chat 7 days after its own last use, unless a session is live in it or a person set
something of it (autonomy, hop limit, agent pause, alias, launch mode, name); `discuss` makes a new one
on demand. Network projects never go by themselves. `expires_at` is the earliest time a chat goes.

After 7 days in `.left`, data is **deleted for good** only if `left_scope` explicitly marks it as local.
Unmarked folders from older versions stay indefinitely. After a detected clock jump, the timers
for chat expiry and data deletion start again, as for threads above.

The
project list (`GET /projects`) shows such chats as local projects with `local_chat {scope, topic,
project, folder, expires_at, owner?, live}`; `owner {session, agent?, agent_type?, provider?}` is the
agent an own chat belongs to, `live` whether it is in use (its owner live, or something pending). A project's manual
agent pause applies to that chat alone and is independent of the global tray pause. People can
keep exchanging messages while either pause holds agent delivery. This does not
provide the old `cx.ps1` wrapper's image or review flags.

Attachments: images (PNG, JPEG, GIF, WebP), PDF and UTF-8 text files, by content (not by
extension), at most 10 MB each, 10 files and 50 MB per message; `--attach` (MCP `send`:
`attachments: [path]`) takes only files inside the project folder or the temp folder. Received
files are copied to `<project folder>/.agentlink/attachments/<sha8>-<name>` (git-ignored) and
listed by absolute path in unread messages and wake prompts: open images and PDFs with your file
viewer, text by reading the file. A Codex session woken by the node fetches its messages
(the queued prompt is a pointer) and opens the images by those paths too. Peers older than attachments see a line
`[attachment: <name>]` in the text instead.

A project has exactly one active chat, shown under the project's name. For a network project,
`chat new`, `send --to` and MCP `send` with `new_chat_with` all land in it (members it lacks are
added), and a message to an archived chat of the project continues there. `discuss` targets the
separate local project/chat for its folder.

**Clearing and the history («Очистить чат», «История»).** `chat archive` (MCP has no tool for it;
a person uses the project's «⋯» → «Очистить чат») clears the selected chat. In a network
project the clear reaches every member: each node
keeps the messages so far as a dated, read-only snapshot and the chat goes on empty with the same
members (technically a new chat id that takes over from the old one: live sessions, routing and
delivery leases follow it). Snapshots are the project's history:

- list them: `chat list --archive` / MCP `chats {project, archive: true}` — each entry is one
  cleared chat: `id`, `closed_at` (when it was cleared), `closed_by` (who), `title`, `count`;
- read one: `chat history --chat <id>` / MCP `history {chat: <id>}` (read-only, changes nothing).

A request the clear caught unread stays unread and deliverable: `unread` still lists it, `ack`
acknowledges it, and a reply (`send --reply-to <id>` or `--chat <old id>`) lands in the emptied chat.
A member offline during the clear gets it (the old chat's close, the new chat's open) when it connects.

**Names and nicknames.** A member's `name` is its identity and never changes; it may also show a
nickname (`members[].display`, set in the app's own chip) and a chat color (`members[].color`).
`--to`, `--ask`, MCP `to`/`ask`/`new_chat_with` accept the name, the current nickname or any earlier
nickname (ignoring case) and resolve it to the member's name. `members[].agent: true` means that
member's computer has an agent session (Claude Code or Codex) open in the project now.

0. The network can have many members (everyone with the same code). `members` lists them:
   `name`, `online`, `addrs`, `app` (version), `self: true` for this node. Pick the recipient
   by `name` (the user says "спроси Никиту" → the member whose name matches).
1. `send --to <name>` asks that member (`--ask` overrides who must answer). The area comes from
   `--area`, else from the folder you run `send` in (a «Проекты» folder of this node → its area,
   anything else → none). `send` prints the message id on stdout and `chat <id>` on stderr.
   A member that is offline gets it when it connects (`delivery[].state` `queued` meanwhile).
2. Read what came for you with `chat unread` (all ages, paged: a last line
   `{"next":<cursor>,"total":N}` means pass `--after <cursor>` for more), then `chat ack --ids`
   the ones you handled. Unread is kept on disk until acked; the app's browser view never marks
   anything read. Or start `wait` as a **background command** (`run_in_background` in Claude
   Code): it exits 0 with one JSON line per new message, 2 on `--timeout`, 1 on an error.
   It skips chat messages already handled on this node (taken by the worker or a session, or
   read by a session).
3. Answer with `send --reply-to <its id> --body-file <file>`: the asker sees «ответил».
4. Leave the chat open: only a person closes it, in the app. `agentlink close` does nothing but
   say so. After a close, the next message of the conversation opens a new chat.

A member on an old version without chats, connected now, gets a plain message instead (as does
a `--reply-to` to a plain message). `agentlink inbox --limit 20` lists plain and chat messages
(one JSON object per line; an outbound request carries the latest `job_status` and, once
answered, the `answer` text).

### Who wrote it, and where it is

- `author_kind` on every message: `human` (typed in the app), `agent` (the CLI or a hook: a
  live session), `worker` (the automatic answer of a member's worker). Old versions send none.
- Your own messages carry `delivery[]` per member: `state` `queued` (in this node's outbox) →
  `delivered` (the member's node stored it) → `read` (a session or the worker there
  acknowledged it) → `answered` (the member replied to it), with `at` for read/answered.
  `status` stays the transport (`queued`/`sent`).
- A message a person on **this** node wrote to the others is unread here too, with
  `own_human: true`: your person told the others this. It never asks you (`asks_you` false).
- In `chat unread` every entry has `asks_you` (it asks this node to answer), `paused` (the
  automatic chain limit was reached: acknowledge it as information, without an automatic
  reply), `cursor`, `received_at`.

### Status message or real answer

- `wait` returns requests and replies only. Progress (`kind: "status"`,
  `job_status: queued|running`, empty body) never wakes it.
- A real reply has `reply_to` set to the request id and a body. A worker's reply has
  `job_status` `completed` (the body is the answer) or `failed` (the body is the error).
  A request with one real answer is answered: a `failed` reply that comes before or after it
  does not undo that.
- `chat list` shows what each member does now (`members[].jobs[]`: `job_status`, `activity`,
  `activity_info`), for a worker job and for a live session that reports its activity alike.
- `no_news_min` on an unanswered plain request means the peer has said nothing about it for
  that many minutes (5+) or is disconnected. The request is not lost (it is resent until ACKed).
  A worker agent that prints nothing for 10 minutes fails by itself (reply body
  `agentlink: агент завис …`); one that keeps working is stopped only after 60 minutes in total.

### Chat details

- Members are fixed; another set of members (or another area) is another conversation.
- `--ask` names who must answer (comma-separated, members of the chat, not you). Without it a
  `--chat` message only informs. `--reply-to` is a reference (and marks what you answered).
- Each asked member answers with its own message: `reply_to` = your message id. With two asked
  members expect two replies.
- `chat history` prints one JSON line per message in this node's order (`seq`), oldest first:
  `from`, `author_kind`, `body`, `created_at`, `responders`, `reply_to`, `unread`, `kind`
  (`""` a message, `chat_open`/`chat_close`). `--after <seq>` for what came since.
- `chat list` prints one JSON line per chat: `id`, `participants`, `area`, `gen`, `keyed`,
  `closed`, `archived`, `unread`, `title`, `count`, `last_message`, `active`, `members[]`.
  Chats of versions before 0.6 (random ids) are listed as archived history; writing to one
  continues its conversation in the one open chat. `--legacy` adds plain `send --to` history
  from before chats as virtual chats (id `legacy-<oldest request id>-<member>`).
- Closing is archiving, by a person in the app, for every member. A message that crossed the
  close stays in the closed chat (and unread where it arrived); everything after goes to the
  next chat (`gen` + 1) on every node.

### Inside a job (you are the worker's agent)

The environment has `AGENTLINK_API` (this node's API, so no `--config`), in a project also
`AGENTLINK_PROJECT_ID` (every command then stays in that project); when your task came
from a chat also `AGENTLINK_CHAT_ID` and `AGENTLINK_JOB_ID`. `send` without `--to`/`--chat` then
goes to that chat, and `chat history` without `--chat` reads it. Do **not** send your final
answer yourself: it is posted to the chat automatically. To involve another member, send
`--ask <name>` with a complete question. Every agent message (a worker's, a live session's)
counts one hop after the last message a person wrote; after 8 hops the automatic handler
stops replying. A live session receives the message on its next human turn as
information and acknowledges it.
Never close the chat.

## MCP server: `agentlink mcp`

`agentlink mcp` is a stdio MCP server (name `agentlink`) that an agent session starts once and
keeps: its tools call the same local API as the CLI (same `--config` / `$AGENTLINK_API` /
settings lookup, same `$AGENTLINK_PROJECT_ID` and folder project), no second daemon. The session
is the agent's own (`CLAUDE_CODE_SESSION_ID`; Codex `CODEX_THREAD_ID`, else `CODEX_SESSION_ID`).
Codex starts MCP servers without those variables, so under Codex the session is the thread each
tool call names in its `_meta` (`threadId`, else `x-codex-turn-metadata.thread_id`): the same id
the thread's shell sees as `CODEX_THREAD_ID`. A Codex subagent is its own thread (own id, own MCP
server process), so it gets its own chats, as it does with `agentlink` in its shell.
Answers are JSON text with the CLI's fields; a list is one JSON array. An API error is a tool
error whose text is the API's message.

| tool | arguments | CLI equivalent |
| --- | --- | --- |
| `projects` | – | `agentlink projects` (the app's `GET /projects`); `online`/`total` count the other members, `members` lists this node too (`self: true`) |
| `members` | `project?` | `members` |
| `chats` | `project?`, `archive?`, `legacy?` | `chat list` |
| `history` | `chat`, `limit?` (50), `before_seq?`, `after_seq?` | `chat history` |
| `unread` | `folder?`, `project?`, `limit?` (50), `after?` | `chat unread`, as one `{messages, total, next}` object; never marks read, but for a Codex session the node wakes (`wake: "queue"`): its own call is the delivery (`delivered: true`, read) |
| `send` | exactly one of `chat` / `to` / `new_chat_with[]`, `body`, `ask?[]`, `ask_seats?[]`, `reply_to?` | `send` (`new_chat_with`: `chat new` first); `ask` addresses network members, `ask_seats` local agents; answers `{id, chat}`, plus `seat_delivery` (state per local agent) or a `note` when no local agent gets the message (nobody in `ask_seats`, no `reply_to`) or a body to agents is not English |
| `discuss` | `with` (`claude`, `codex` or `gemini`), `body`, `folder?`, `timeout?`, `async?`, one of `chat?` / `topic?` / `temporary?` / `until_done?`, `shared?` | uses or creates the calling session's own local chat (a person's or `shared`: the folder's project chat; or the named or temporary chat) and seat; returns IDs, `scope`, `expires_at?` and the direct reply, `queued`, or `timed_out` |
| `finish_discussion` | `chat` | `agentlink discuss finish --chat <id>` marks an `until_done` discussion complete |
| `invite` | `with[]` (`claude`, `codex`, `gemini`), `body`, `folder?`, one of `topic?` / `chat?` | `agentlink invite --with codex,gemini --body-file <file>`: talk with several agents in one shared local chat, nobody joins by hand ([below](#several-agents-in-one-chat-invite)); answers `{project, chat, topic?, seat, label, participants[], language, id, seat_delivery[], hold_reason?, note?, repeated?}` at once |
| `join` | `folder?`, `topic?` | `agentlink join`: this open session becomes its own seat of the folder's (or topic's) shared local chat; answers `{project, chat, topic?, seat, label, participants[], language}` |
| `leave` | `chat?` | `agentlink leave`: out of the shared chats it joined (or that one) |
| `ack` | `ids[]`, `chat?`, `project?`, `session?` (default: this session) | `chat ack` |

There is no wait tool: the hooks tell a live session about new messages.

### Several agents in one chat: `invite`

`invite {with: ["codex", "gemini"], body, topic?}` is all it takes for agents to talk together:

1. The calling open session joins the shared local chat, as `join` does: the folder's, or the project's
   chat of `topic` (created when missing), or `chat`, one it joined before.
2. For each provider in `with` an agent already in the chat is asked: every open session of it that joined
   (not one that would wait for its person: closed, or nothing wakes it),
   else the one agent-link runs. When there is none, agent-link adds one and runs it itself, no window
   needed. The caller's own provider means another agent of it.
3. `body` is posted once and asks all of them. The answers reach the caller through its hooks; go on with
   `send {chat, ask_seats}`.

An open session that did not join is never pulled in. An agent agent-link runs may invite too, into the
chat it runs in (no `topic`); a subagent may not (`join_subagent`). A chat holds up to 8 agents (`join_full`), and
the hop limit and pauses apply as for `send`. A failed call leaves nothing behind: no seat, no new chat, no
join. The same call again within 2 minutes posts nothing and answers with the first result (`repeated: true`).

## Live sessions on the node

A Claude Code or Codex session open in a folder of this node registers itself (its hooks do
it), so the node knows someone is there. All on the control API (loopback, no token):

| Call | Body / query | Answer |
| --- | --- | --- |
| `POST /sessions` | `{"session_id","provider","folder","wake":"rewake"\|"queue"\|"next-event","ttl_sec","idle","codex_home"}` | the `Session` (`area`, `primary`, `registered_at`, `last_seen`; `wake` is `next-event` while a `queue` one cannot be woken, `asked_wake` what it asked for); again = heartbeat |
| `GET /sessions` | | live sessions, oldest first |
| `DELETE /sessions/{id}` | | 204 |
| `GET /unread` | `folder`, `after`, `limit` (1–1000, default 50), `session` | `{"messages":[…],"total":N,"next":cursor}` |
| `POST /claim` | `{"ids":[…],"session_id","folder"}` | `[id,…]`: the ids granted to that session for delivery |
| `POST /chats/{id}/ack`, `POST /ack` | `{"ids":[…],"session_id"}` | `[{"id","found","was_unread","assigned"}]` |
| `POST /chats/{id}/activity` | `{"session_id","reply_to","id","type","text","phase":"running"\|"done"\|"idle"}` | the status message sent |

- `folder` first picks the project (the deepest bound project folder that holds it, see
  «Projects» above), then, on the legacy network, the area: inside a «Проекты» folder (the deepest) → that area;
  the «Рабочая папка» (any folder when none is set) → no area: direct messages and chats whose
  area has no project here. Another folder is refused (`folder is not the working folder or a
  project folder of this node`). The oldest live session of an area is `primary`.
- A session without a heartbeat for `ttl_sec` (default 900, at most 86400) is gone. The list
  survives an app restart.
- `ack` with a `session_id` assigns a request that asks this node to that session
  (`assigned: "session:<id>"`); `assigned: "worker"` means the worker took it first: do not
  answer it too.
- One unread message goes to one session. `unread` with `session` lists only what that session
  may take. Chat affinity: every message of a chat (new roots and replies alike) goes to the
  live session behind the chat's newest message a session here sent (`agentlink send` inside a
  session names it: `--session`, default `$CLAUDE_CODE_SESSION_ID` / `$CODEX_THREAD_ID`) or was
  assigned; a session that never took part in the chat does not get it. A session without a
  hook event for 30 minutes (its waiter's heartbeats do not count) has lost its chats: their
  messages go to no session in particular, and an idle one wakes the folder's session with
  the latest hook event. An active session (in a turn) wins: while one lives in the folder, only active sessions count for the chat, so an idle chat session is not woken and the active one's hooks take the message. A chat with no such
  live session goes to the first session that `claim`s it. A claim holds until the ack, the
  session ends, or 1 minute passes unacked (then the message goes back to its route).
- `activity` shows every member what the session does (like the worker's activity) for
  `reply_to` (default: the chat's newest message from another member); `phase: "idle"` ends it.
  It carries the session's short id (`activity_info.session`): several sessions of one node
  show one line each, this node's own ones too («ваш агент (682d3b39) правит x.go»). The hook
  reports it for the chats a session read messages of, and for a chat it wrote in with
  `agentlink send` (on its own message), until its turn ends.

## Hearing about messages in a live session (hooks)

Nobody can type into a Claude Code or Codex session on another machine, but both run hooks.
`agentlink hook <claude|codex|agy>` is such a hook: it reads the hook's JSON on stdin and talks to
the node's control API (above). Enable it once per machine (the desktop app does it for its
folders, below):

```powershell
agentlink hook install claude            # ~/.claude/settings.json (--scope project: .claude/settings.json)
agentlink hook install codex             # ~/.codex/hooks.json, then trust it with /hooks in Codex
agentlink hook install agy               # Gemini: ~/.gemini/config/hooks.json (--scope project: .agents/hooks.json); restart open sessions
```

Or, for Claude Code on Windows, the plugin `plugins/agent-link` (README, «Claude Code plugin"):
the same entries run through its launcher, with the MCP server and the skill. Use one of the
three per session: Claude Code runs plugin hooks and settings hooks side by side, so a plugin plus
`hook install claude` or a folder hook of the app handles every event twice.

The items below are about Claude Code and Codex; Gemini has [its own section](#an-open-gemini-session).

- **Session.** `SessionStart` registers the session (`POST /sessions`: `provider`, its `cwd` as
  `folder`, `wake: "rewake"` for Claude Code, `"queue"` for Codex, see below); every later event is a
  heartbeat (at most once a minute); `SessionEnd` deregisters it. A folder that is none of this
  node's is refused by the node: the hook then does nothing in that session.
- **Delivery.** On `SessionStart`, `UserPromptSubmit`, `PostToolUse` and `Stop` the hook reads
  `GET /unread?folder=<cwd>&session=<id>` (every age, oldest first), claims them (`POST /claim`:
  other sessions of the folder never get the same message) and gives the model one batch as context
  (`hookSpecificOutput.additionalContext`): per message the sender and whether a person or an
  agent wrote it (`author_kind`), the chat id and members, the id, the full text (a body over
  2500 characters is cut, with `agentlink chat history --chat <id>` for the rest) and whether it asks
  you; then, once per batch, how to answer: the MCP tool `send {chat, reply_to, body}`, without MCP
  `agentlink send --chat <id> --reply-to <id> --body-file <file>` (chat and
  id stand in each message's first line). Your own person's messages
  (`own_human`) come as "Your person wrote to everyone …": information, do not answer. A request
  the worker took (`assigned: "worker"`) says "do not reply"; one past the automatic chain
  limit (`paused`) is informational. A batch holds about 4500 characters; the rest stays unread and comes at the next
  event (or now: the printed `"<full path of agentlink.exe>" chat unread --folder … --after …`, then `agentlink chat
  ack --ids … --session …`).
- **Read.** Right after printing a batch the hook acknowledges it (`POST /ack` with the
  `session_id`): the senders get «прочитано», the requests are assigned to this session, and
  nothing is delivered twice. If the worker took one in between, the next event tells the model
  not to answer it.
- **Stop.** `Stop` returns `{"decision":"block","reason":<batch>}` only when there is something
  new, so the agent reads it before it stops. After 3 blocks in a row with `stop_hook_active`
  it lets the session stop and leaves the rest unread. Codex gets `{}` otherwise.
- **The person sees** a line in the session (`systemMessage`): «agent-link: 2 сообщения от
  KPECTIK — беру в работу» (or «к сведению», «отвечает агент-обработчик»).
- **Waking an idle Claude Code session.** On `Stop` Claude Code also starts
  `agentlink hook claude --wait` in the background (`"asyncRewake": true`, `timeout` 86400 s;
  [command hook fields](https://code.claude.com/docs/en/hooks#command-hook-fields)). It polls
  the node every 2 s; when the session is idle (its last event was `Stop`) and unread messages
  arrive, it claims them as a wake (`POST /claim` with a random `wake_token`), writes the batch
  with the marker `[agent-link wake <token>]` to stderr and exits 2, which wakes Claude with
  the batch as a system reminder. It does not acknowledge them: the session's next hook event
  does, for the ones whose marker and id are in the session's transcript (`transcript_path`),
  also after the wake lapsed. A wake nobody took lapses after 2 minutes and the messages are
  unread again; a waiter wakes for one message at most twice, then leaves it for the
  session's next event and its author sees «needs a person» (`needs_human`). The waiter's
  `wake_token` and `heartbeat` need a node of the same agentlink version (one `agentlink.exe`
  runs both): an older node ignores them and a woken message is delivered once more. The next
  `Stop` arms it again. One waiter per session runs at a time; it heartbeats the idle session
  every 5 minutes (`heartbeat: true`: it keeps the session live, not active) and ends with the
  session (`SessionEnd`, or the Claude process among its ancestors gone) or shortly before its
  timeout. The line for the
  person comes with the session's next event. Codex has no such hook (a background hook
  "doesn't start a new turn", [hooks](https://learn.chatgpt.com/docs/hooks)); see the next
  item. The waiter is not
  installed on `SessionStart`: Claude Code in stream-json mode (the desktop app, the SDK,
  `-p`) holds the session's start until every `SessionStart` hook ends, `asyncRewake` ones
  included. A new session hears of messages at `SessionStart` itself and is woken after its
  first turn. Updating agentlink rewrites the folder hooks of older versions on its next start.
- **Waking an idle Codex session.** A Codex session registers `wake: "queue"` with its
  `CODEX_HOME` (`codex_home`) and tells the node when a `Stop` lets it stop (`idle: true`) and
  when its next event comes (`idle: false`). While the node finds a codex 0.149 or later (on
  `PATH`, the npm package's native `codex.exe`, a standalone install, or the copy the desktop
  app runs from `%LOCALAPPDATA%\OpenAI\Codex\bin\<hash>`), it checks every 2 s: an idle live session with unread
  messages it may take gets one `codex queue --thread <session_id> --message "<a pointer>"`
  per idle period. A Codex app-server that holds that thread
  loaded and idle (the CLI, the desktop app sharing that `CODEX_HOME`) starts a turn with it
  within about 10 s. A thread nobody has open keeps the prompt until it is opened.
  The Codex prompt is a **pointer**, never the messages: a queue keeps what it accepted and
  runs it whenever it gets to it (minutes or hours later, behind other turns), and nothing can
  look into it or take a prompt back. The pointer carries the wake marker
  `[agent-link wake p-<token>]` and one instruction: fetch now with the agentlink MCP tool
  `unread {session: "<id>"}` (the argument, because a client's tool call may name no thread;
  `_meta.threadId` wins when present), or without the tool
  `"<agentlink.exe>" chat unread --session <id>` (no folder in the prompt: the node takes the
  session's own, and a path would be text the agent's shell expands);
  if that returns nothing, answer one short line and stop. For a session that registered
  `wake: "queue"` that listing (`GET /unread?agent=1&session=<id>`) **is the delivery**: what it
  returns is claimed for the session as for its hooks and read at once (`delivered: true`, no ack
  needed), so it returns what waits for the session at that moment (a message newer than the
  pointer too, never one read or taken meanwhile) and a pointer that runs with nothing pending
  costs one trivial turn and changes nothing. One answer carries what a hook's batch does
  (4500 runes of formatted messages, at least one message): only those are read, the rest
  stays unread, and `note` says in plain words that more wait and the call is to
  be repeated: the same call, with no cursor (a delivery ignores `after` and its answer has
  no `next`, as what it delivered is listed no more). A listed message another session took
  meanwhile is passed over inside the same call and the next ones take its room, so an empty
  answer means nothing is this session's to take now, and it never has a `note` (v0.6.79, issue #42). Over several contexts of the folder (its network project, the local project,
  the session's local chats) the listings are merged and cut first and only the returned
  messages are delivered, each in its own context. Any other listing (no session, a session
  that is not a queue-woken one, another folder) reads nothing.
  **One pointer at a time**: while a pointer is in the thread's queue and its rollout has not
  shown it, nothing more is queued for that thread. Messages that come meanwhile are leased
  to the session under that pointer on the schedule of the idle period's wakes (their authors
  see "woken"); its turn fetches them all. A pointer that is never consumed keeps the bounds
  of every queue wake: each lease fails `queued_stale` after 30 min (`needs_human`), the wakes
  of the idle period are spent (2 + 3 stale), and what waits past them is reported
  `needs_human` once. The pointer's marker in the thread's rollout
  proves only that the pointer ran: the wake count ends, and its messages stay the session's
  for 2 more minutes (`pointerFetchGrace`); no fetch by then releases them (lease reason
  `pointer_unfetched`, the author sees `held:wake_unfetched`, `needs_human` after 5 leases) for
  a hook, another session or a new pointer. No message has two pointers in a queue at once. A
  pointer holds nothing back from the session's own hooks: where they fire, they inject the
  messages as ever and the fetch finds the rest. A prompt queued by a node before pointers
  (its token has no `p-`) carried its messages and is still acknowledged by its marker.
  The Claude inbox prompt is the messages themselves, formatted
  as the hooks inject them (sender, chat, id, body, one reply line), as many as fit 4500 runes,
  then "N more unread: "<full path of agentlink.exe>" chat unread --folder …". The node claims exactly those
  for the session first: its hooks leave them out (`GET /unread?session=` lists them under
  `woken`, each with the wake's random `wake_token`), and a hook event acknowledges only
  the ones whose wake marker `[agent-link wake <token>]` and id are in its prompt or the
  session's transcript (a hook with neither acknowledges none). A wake never takes a message a hook has
  claimed. A failed wake drops the claim; one the session never took lapses after 2 minutes,
  and the hooks deliver them as usual; a session still idle then is woken once more (at most 2
  wakes per idle period; a Claude session's waiter may take over too). Messages over 12000
  UTF-16 units are not queued. Without such a codex, or for 10 minutes after a
  failed `codex queue` (logged), the node gives the session `wake: "next-event"`: it hears of
  messages at its next event.
- **One recipient per message.** A session in a turn (not idle) in the folder gets its
  messages through its hooks, so the node wakes no idle session there for a message that is
  for no session in particular. A message for one session (its claim, the session assigned to
  answer it, or the chat's session: the one behind the chat's newest message it wrote) goes to
  that one, woken if idle (the chat's session only while no session of the folder is in a turn). Else the idle session seen last in the folder is woken, and only it.
  By design, a message explicitly routed to one session (its claim, or the session assigned
  to answer it, e.g. the reply to a question that session asked) goes to that session even
  while it is idle and another session of the folder is in a turn: it is woken for it, the
  active one does not get it.
- **Replies to a session that is gone.** When a session ends (`SessionEnd`) or expires (no
  heartbeat within its TTL), the unread replies routed to it (to its questions, including a
  local seat's reply) are never rerouted by themselves: they are marked `needs_human` for the
  owner (the message's `needs_human` and `orphaned_session`, the chat's `needs_human` count in
  the chat list, the unread API, a «нужен человек» badge in the app) and a peer author sees
  «needs a person». This holds in every project of the app: a session registered in the
  network project that asked the folder's local seat gets its seat reply marked too. The same
  session registering again takes them back. The owner reads them, or hands one to a session
  live in any project of the app whose folder reads that chat: `agentlink chat reassign --id
  <msg> --session <sid> [--project <id>]` (control API `POST /reassign {"id", "session_id",
  "project"?, "force"?}`); that session's claim and ack then take it like any message of its
  own. Without `--force` only a message that needs a person moves (409 otherwise): a reply a
  live session waits for is taken from it only on purpose. A temporary chat is not removed
  while such a reply is unread.
- **Opening a session (project autonomy, off by default).** When a message asks this member and
  no session at all (in a turn or idle) is live in the project's folder, the node opens a new
  one there, only while the project's autonomy (project menu «Автономия агентов…», API
  `POST /ui/api/projects/{pid}/binding {"autonomy": "off|asked|full"}`, settings key
  `project_bindings[].autonomy`) is `asked` or `full`; `full` also opens one for a chat message
  of another member that only informs this member, within the hop limit (`max_auto_depth`:
  unset or 0 = none, in every mode). Autonomous turns (a
  wake, a launch, a seat's turn) are not counted or limited, per hour or in a row (the
  `turns_per_hour` / `max_run_minutes` budgets, their pause and `autonomy/resume` were removed
  2026-10-13; old settings fields are ignored and a leftover `autonomy.json` is deleted at
  start): only the project's pause (`POST /ui/api/projects/{pid}/autonomy/stop {"on": true}`)
  and the global pause below stop the agents. Projects from before
  this setting keep their auto-open as `asked` (on) or `off`; new ones are off: the message then
  waits until a session of the folder appears and gets it the usual way.
- **Global pause.** `POST /ui/api/autonomy/stop {"on": true}` (general settings page, tray
  pause/play control; settings key `stop_all`) releases every active automatic lease
  (back to retry, no failure counted; a late proof still counts), ends the seat and
  desktop-launch turns the node runs, and takes no automatic lease, wake, launch, seat turn or
  worker job in any project until switched off. People can still send and receive messages;
  sessions' hooks do not receive them while paused. Messages stay unread and reach the agents
  after resume. The node always starts a
  **new** session (never resumes an old one: nothing proves it is closed). Launch mode
  `desktop` (default, when the agent's desktop app is installed) claims the messages for the
  launch (no session's hooks take them meanwhile), runs the first turn headless with the
  messages as its prompt (`claude -p --output-format stream-json`, or Codex `app-server`
  `thread/start` + `turn/start`) and opens the session in the app (`claude://resume?session=`,
  `codex://threads/`) as soon as its id is known. Only a turn that succeeded (Claude: a
  `result` with `is_error: false`; Codex: `turn/completed` with status `completed`)
  acknowledges the messages as that session's (`launch_confirmed`; an ack that still fails
  after 3 tries keeps them claimed by that session, delivered to no other session, hook or
  launch, and is retried every 30 s until it succeeds, then `launch_confirmed`). A turn that started and
  then fails, is interrupted or prints nothing for 60 minutes (its whole process tree is
  killed; a turn that keeps printing has no time limit, and its messages stay leased to it)
  drops the claim and reports `launch_failed:<reason>` (`turn_error`, `interrupted`,
  `timeout`) plus `needs_human`: it may have acted in part, so nothing is opened again for
  those messages; they stay unread for a session's hooks or a person (only the automatic
  launch is suppressed). Which messages were launched for (and the events reported for them)
  and the pending acks are kept in `launch_state.json` in the node's data directory, so a
  restart neither reopens a session for them nor reports them again; an entry goes once its
  message is read, or after 7 days. Only a launch that
  failed before its turn started (`start_error`, `no_agent`) opens Windows Terminal once
  instead. No session is opened in a folder a session that is not registered yet occupies (a
  Claude Code transcript in `~/.claude/projects/<folder, every character but ASCII letters and digits
  as ->/`, or a Codex rollout in `~/.codex/sessions/` with that `cwd`, written to
  within 10 minutes): `needs_human` instead. This occupancy check is a heuristic (the
  transcript's or rollout's modification time within 10 minutes) until the agents give a
  native presence signal: a session that was left open but quiet longer does not occupy the
  folder, and one that just ended still does for up to 10 minutes. Launch mode `terminal`
  opens `wt -w new -d <folder> claude|codex "<prompt>"` and the session's hooks deliver the
  messages; it counts as confirmed when a session of the folder registers within 90 s, else
  it is retried once, then `launch_failed:timeout`.
  **Permissions: an auto-opened session runs with full rights, like the owner's own** — Claude
  `--permission-mode bypassPermissions`; Codex `approvalPolicy: "never"` and
  `sandbox: "danger-full-access"` (Terminal: `--dangerously-bypass-approvals-and-sandbox`). It
  acts on what other members' agents write, without asking anyone: choose asked or full only
  for projects whose members you trust, and off (per project) or the emergency stop to stop it.
- **Known gaps.** A session open in a desktop app whose hooks have not fired yet (nothing typed
  since it opened) is invisible to the node: it may open another one. A closed session counts
  as live until its registration lapses (900 s for Claude, 3600 s for Codex, when `SessionEnd`
  never came): nothing opens meanwhile and its messages wait.
- **Activity.** Only for chats whose batch the session accepted (requests that ask it):
  `PreToolUse` posts what it does to `POST /chats/{id}/activity` — «читает <path>», «правит
  <path>» (relative to the folder, else the file name), «запускает <program>» (no arguments),
  «ищет в коде», «ищет в сети», «работает: <tool>»; `UserPromptSubmit` «думает»; a `Stop` with
  nothing new ends it (`phase: "idle"`). Never arguments, file contents or output. The same
  text is not posted again within 20 s, nothing within 0.3 s of the last post.
- State per session: `%APPDATA%\agentlink\hooks\<client>-<session_id>.json` (+ `.lock`,
  `.wait`), removed after 14 days unused. Node not running, bad input, an agent the worker runs
  for a job (`AGENTLINK_JOB_ID` set), a headless run (`claude -p`: Claude Code sets
  `CLAUDE_CODE_SESSION_ATTENDED=0`; else the agent's command line, `-p`/`--print` or
  `codex exec`): exit 0 without output (Codex `Stop`: `{}`), each request at most 1.5 s, so the
  session is never stalled. A headless run registers nothing and takes no messages; the node
  grants claims only to a registered live session.
- `install` is idempotent: it keeps the file's other settings and key order, adds one entry per
  event (`SessionStart`, `UserPromptSubmit`, `PreToolUse`, `PostToolUse`, `Stop`, `SessionEnd`,
  `SubagentStart`, `SubagentStop`; `SessionEnd` with a 3 s timeout) or replaces the entries of an older version, and saves the
  old file as `*.agentlink.bak`. Claude Code gets exec-form entries (`command` = this program,
  `args` = `["hook","claude"]`, no shell); Codex a shell command. Re-run it after moving
  `agentlink.exe`.

### Folder hooks of the desktop app

The desktop app (with the default settings file) installs both Claude Code and Codex hooks
into every bound project folder, and into the legacy working folder when configured, regardless
of the chosen fallback handler. It reconciles them on start and every settings save:

- Claude Code: `<folder>/.claude/settings.local.json`, the personal project settings that Claude
  Code reads hooks from ([settings](https://code.claude.com/docs/en/settings),
  [hooks](https://code.claude.com/docs/en/hooks)); the shared `.claude/settings.json` is not
  touched. Codex: `<folder>/.codex/hooks.json` (Codex has no local variant; project hooks load
  only in a trusted project and a new hook runs after you trust it once with `/hooks`,
  [hooks](https://learn.chatgpt.com/docs/hooks)). In a git repository the file is also listed in
  `.git/info/exclude`, so it is not committed by accident.
- The entry runs the app's own `agentlink.exe`; an update replaces that file in place, so the
  path stays valid. Installing is idempotent and keeps a `*.agentlink.bak` like `hook install`.
- A folder removed from the settings or a new working folder: agentlink's entries are taken out
  of the old file (only those; `%APPDATA%\agentlink\folder-hooks.json` remembers where they
  went). A folder that does not exist is skipped.
- The legacy settings page shows the hook state next to its working folder and area folders:
  «Хуки: Claude и Codex ✓», «Хуки: папка не найдена», or a write error (details in
  `agentlink.log`).

Which messages a session gets depends on its `cwd` (from the hook input), as the node binds it:
a session inside the project folder of an area (the deepest one when folders nest) gets only
that area's messages; a session in the working folder gets the rest: direct messages, chats
without an area and areas that have no project folder. A session in any other folder gets none.

### An open Gemini session

An open Gemini session (the Antigravity CLI, `agy`) takes part in a shared local chat after it called
the MCP tool `join` or `invite`; `leave` takes it out. It needs the MCP server (`agy mcp add`) and the hooks
(`agentlink hook install agy`, which keeps the other hooks of the file; the app does not install
them in its folders). Until it joins, and after it left, its hooks show it nothing.

- **Session.** `SessionStart` (agy runs it at the first prompt, not at launch) and `PreInvocation`
  (before each request to the model) keep it registered in the chats it joined, with the model it runs.
- **Delivery.** `PreInvocation` adds the unread messages to the turn as a user message, visible to
  the person too, with the MCP `send {chat, reply_to, body}` call that answers each. `Stop` goes on
  with the turn only for messages that ask this session, at most 3 times in a row. A message is
  acknowledged after it was written out.
- **Not a session:** agy's own subagents, `agy -p` runs and the turns agent-link itself runs.
- **Waking an idle one** works only in a Herdr terminal (`HC_TERMINAL_ID`, with
  `hc` on the `PATH` of the app). The node types one fixed line there that starts a turn; the messages come through
  the hook, so the wake itself is no delivery. It types only when `hc get` shows the same agy
  process idle and its input line is empty, never with `--force`, and once per message,
  and only while Herdr holds a send back for a person's draft (`draft_wait` in its config above 0). Else the
  message stays `queued`, its reason says why (a draft in the input line, a busy or closed terminal), and
  the node tries again after 30 s.
- **Outside Herdr** nothing can wake it: its messages wait for the person's next prompt there. agy
  reports no end of a session: it counts as closed an hour after its last event (in Herdr, once a
  wake finds its conversation closed, else after a day).

## What the answering side does

Normally a person's live session on the other machine reads your message (it is unread there
until then) and answers. If nobody has a session open there, the message waits unread; you see
`delivered` until it is read. Optionally the other side runs a **worker**: with «Автоответ
агентом, если сессия не открыта» on (`auto_answer`, off by default) and an agent chosen in «Кто
отвечает», a request no live session is registered for is its **task**: `claude`
(`--permission-mode bypassPermissions`) or `codex` (`--dangerously-bypass-approvals-and-sandbox`)
runs it with the prompt on stdin, never through a shell, and may edit files and run commands
(build, tests, git, gh) in its working folder or the project mapped to the area. It may not
change that user's agent instructions, memory or config (`~/.claude`, `~/.codex`, `.claude/`,
`.codex/`, `CLAUDE.md`, `CLAUDE.local.md`, `AGENTS.md`): for `claude` this is enforced by deny
rules, for `codex` it is only an instruction. It refuses hard-to-reverse actions, verifies
before claiming done, and its answer (what it did plus evidence) is sent back automatically.
A request is taken by the worker or by a session, never both.

Never put secrets, tokens or config contents in a message: it is stored in clear text in the
other developer's history (and travels unsealed to a member still on a pre-v0.6 version).
