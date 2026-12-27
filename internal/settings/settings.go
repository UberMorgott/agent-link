// Package settings holds the desktop app's per-user configuration, stored
// with the pairing code in %APPDATA%\agentlink\config.json.
package settings

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/UberMorgott/agent-link/internal/config"
	"github.com/UberMorgott/agent-link/internal/fsutil"
	"github.com/UberMorgott/agent-link/internal/worker"
)

// DefaultAPI is the loopback address of the local web UI and control API.
const DefaultAPI = "127.0.0.1:7520"

// Settings is what the settings page edits. Only Node is required: without a
// code the node does not start, without Peers it runs, looks for members on
// the local networks and waits to be dialed.
type Settings struct {
	// Version is the file format (Version); Load migrates older files and
	// refuses newer ones.
	Version int    `json:"version"`
	Node    string `json:"node"`
	Code    string `json:"code,omitempty"` // 6-character pairing code, same for every member
	// Peers are the addresses added by hand (IP, port optional); names are
	// learned from the handshake unless set. Members learned from them or by
	// discovery live in the node's own table, not here.
	Peers     []config.Peer `json:"peers,omitempty"`
	Handler   string        `json:"handler"` // worker.HandlerNone|HandlerClaude|HandlerCodex
	WorkDir   string        `json:"work_dir,omitempty"`
	Autostart bool          `json:"autostart"`

	// PeerAddr and PeerName are the single peer of v0.5 and earlier. Load and
	// Normalize move them into Peers; a posted peer_addr adds one address.
	PeerAddr string `json:"peer_addr,omitempty"`
	PeerName string `json:"peer_name,omitempty"`

	// "Дополнительно" on the page; all optional.
	Listen string   `json:"listen,omitempty"` // empty: every interface, port 7420
	API    string   `json:"api,omitempty"`    // empty: DefaultAPI; applies on the next start
	Areas  []string `json:"areas,omitempty"`
	// Projects maps an area name to the project a request addressed to that
	// area is handled in. Without an entry a request runs in
	// WorkDir. Edited in «Проекты» on the settings page; Normalize declares
	// every project area in Areas.
	Projects map[string]Project `json:"projects,omitempty"`
	// Discovery looks for members on the local networks (UDP beacons); nil means on.
	Discovery *bool `json:"discovery,omitempty"`
	// MaxJobs is how many requests the agent answers at once, 1..worker.MaxMaxJobs;
	// 0 means worker.DefaultMaxJobs.
	MaxJobs int `json:"max_jobs,omitempty"`
	// AutoAnswer («Автоответ агентом, если сессия не открыта») lets the handler's
	// agent answer a request headless when no live agent session is registered
	// for its area; nil means off (the default, also for configs from before it).
	// A save without the field keeps it.
	AutoAnswer *bool `json:"auto_answer,omitempty"`
	// AutoUpdate installs a newer GitHub release by itself; nil means on.
	// It has its own switch and is kept when the form is saved.
	AutoUpdate *bool `json:"auto_update,omitempty"`
	// StopAll is the emergency stop of every project's agents
	// (node.SetStopped): no agent session is woken, opened or run by the
	// app while it is on; messages wait unread. It has its own switch (web UI,
	// tray) and is kept when the form is saved.
	StopAll bool `json:"stop_all,omitempty"`
	// ChatColor is this member's own chat color in every project
	// (node.ChatColors; "" the default one its name derives). It has its own
	// control (the appearance panel) and is kept when the form is saved.
	ChatColor string `json:"chat_color,omitempty"`
	// Nickname is how this member shows itself to the others in every project
	// ("" its Node name); NicknameAliases are its earlier nicknames, which keep
	// resolving to it. Node stays the identity. Kept like ChatColor.
	Nickname        string   `json:"nickname,omitempty"`
	NicknameAliases []string `json:"nickname_aliases,omitempty"`

	// Secret is the long shared secret of configs written before pairing
	// codes; used only while Code is empty. Never sent to the page.
	Secret string `json:"secret,omitempty"`
	// AgentPath is the absolute path of the agent program (.exe, .cmd, .bat)
	// when it is not on PATH. It replaces only the command name: the handler's
	// arguments stay.
	AgentPath string `json:"agent_path,omitempty"`
	// ClaudePath and CodexPath are the programs for project seats. The legacy
	// handler keeps AgentPath for compatibility with earlier settings.
	ClaudePath string `json:"claude_path,omitempty"`
	CodexPath  string `json:"codex_path,omitempty"`
	// NativeClaude turns on Claude Code's in-process hooks module in place of
	// the shell hooks and `agentlink mcp` (config.Config.NativeClaude); off
	// by default. It has no control on the page and is kept when the form is
	// saved; a session asks at its start.
	NativeClaude bool `json:"native_claude,omitempty"`
	// HandlerCommand replaces the built-in agent command (argv, used by tests)
	// and wins over AgentPath.
	HandlerCommand []string `json:"handler_command,omitempty"`

	// Bindings are the projects this member takes part in, with their
	// secrets. Never sent to the page: the invite reveal is the only way out.
	Bindings []ProjectBinding `json:"project_bindings,omitempty"`
}

// ProjectBinding is this member's local record of one project: the invite's
// parts and its own choices. Nothing of it is sent to other members.
type ProjectBinding struct {
	ID     string   `json:"id"`              // project id (config.ValidProjectID)
	Epoch  uint32   `json:"epoch"`           // config.ProjectEpoch in v1
	Secret string   `json:"secret"`          // canonical base32 of 16 random bytes
	Alias  string   `json:"alias,omitempty"` // this member's own name for it, ≤ maxAlias runes
	Dir    string   `json:"dir,omitempty"`   // bound folder; "" = none
	Peers  []string `json:"peers,omitempty"` // bootstrap addresses typed by the user (host:port)
	// Scope separates this member's private agent chat from the network chat
	// for the same folder. Missing means the pre-existing network behavior.
	Scope string `json:"scope,omitempty"`
	// StopAgents holds this member's agents in this project. Human messages
	// continue; agent delivery resumes when the switch is cleared.
	StopAgents bool `json:"stop_agents,omitempty"`
	// AutoOpen is the auto-open switch of files before Autonomy: Load and
	// Normalize turn it into Autonomy (true: asked, else off) and drop it.
	AutoOpen *bool `json:"auto_open,omitempty"`
	// Autonomy is how far this member's agents work by themselves in the
	// project (node.SetAutonomy): AutonomyOff ("" too) opens no agent session
	// by itself, only sessions already there get messages; AutonomyAsked opens
	// a visible session in Dir when a message asks this member and none is
	// live there; AutonomyFull also for messages that only inform it, with the
	// budgets below. An opened session runs with the owner's own agent
	// permissions.
	Autonomy string `json:"autonomy,omitempty"`
	// MaxAutoDepth is the hop limit of an automatic chain of agents: past it a
	// request waits for a person. nil follows the mode (DefaultMaxAutoDepth,
	// in full mode none); 0 is none.
	MaxAutoDepth *int `json:"max_auto_depth,omitempty"`
	// LaunchMode is where such a session opens (node.SetLaunchMode):
	// "desktop" (the default, "") the agent's desktop app when installed,
	// "terminal" Windows Terminal.
	LaunchMode string `json:"launch_mode,omitempty"`
	// Chat makes a local binding one agent chat of discuss beside the folder's
	// project chat: a named topic or a temporary chat, with no bound folder of
	// its own (Dir ""), so folder routing never picks it.
	Chat *LocalChat `json:"local_chat,omitempty"`
}

// LocalChat is a local agent chat that is not a folder's project chat
// (ProjectBinding.Chat).
type LocalChat struct {
	// Temporary chats are removed once idle for a day, any other, with a Topic or
	// UntilDone too, once unused for a week (app.gcLocalChats). At least one of
	// Temporary and Topic is set; both
	// only for an owned chat (a topic of one agent, removed with it).
	Temporary bool   `json:"temporary,omitempty"`
	Topic     string `json:"topic,omitempty"`
	// UntilDone keeps a private discussion until its caller explicitly finishes
	// it, or nobody used it for a week.
	UntilDone       bool `json:"until_done,omitempty"`
	FinishRequested bool `json:"finish_requested,omitempty"`
	// Owner is the agent the chat belongs to: discuss routes its calls here
	// by (Project, Owner, Topic), and the chat retires when it ends. nil for a
	// shared chat (a person's, or one asked for with shared).
	Owner *LocalChatOwner `json:"owner,omitempty"`
	// Unowned marks a temporary chat of no owner made by this build (a
	// person's, a seat's, shared): OwnerOf never takes its first session for one.
	Unowned bool `json:"unowned,omitempty"`
	// Retired is when the chat was closed for its owner's end (its seats
	// removed); such a chat stays only while an unread reply holds it, hidden,
	// and discuss never routes to it again.
	Retired time.Time `json:"retired,omitzero"`
	// Project is the local project of the folder it belongs to; "" for a chat
	// of sessions outside any project folder.
	Project string `json:"project,omitempty"`
	// Folder is where its agents work (absolute); not a binding of the folder.
	Folder string `json:"folder"`
	// Sessions are the agent sessions that used it, the creator first.
	Sessions []string `json:"sessions,omitempty"`
	// LastUsed is its last discuss call.
	LastUsed time.Time `json:"last_used,omitzero"`
}

// LocalChatOwner is the agent a local chat belongs to: a session of Provider
// and, for a subagent of it, Agent (its agent_id) and AgentType; Agent "" is
// the session's main agent.
type LocalChatOwner struct {
	Session   string `json:"session"`
	Agent     string `json:"agent,omitempty"`
	AgentType string `json:"agent_type,omitempty"`
	Provider  string `json:"provider,omitempty"`
}

// valid reports ids of at most 128 printable ASCII characters and no line
// breaks; Session is required.
func (o LocalChatOwner) valid() bool {
	ok := func(s string) bool {
		return len(s) <= 128 && !strings.ContainsFunc(s, func(r rune) bool { return r < 0x21 || r > 0x7e })
	}
	return o.Session != "" && ok(o.Session) && ok(o.Agent) && ok(o.Provider) && len(o.AgentType) <= 128 &&
		!strings.ContainsAny(o.AgentType, "\r\n")
}

// OwnerOf is lc's owner: Owner, else for a temporary chat of an older build
// (not Unowned) the session that made it (Sessions[0]); nil for none.
func (lc *LocalChat) OwnerOf() *LocalChatOwner {
	switch {
	case lc == nil:
		return nil
	case lc.Owner != nil:
		return lc.Owner
	case lc.Temporary && !lc.Unowned && lc.Topic == "" && len(lc.Sessions) > 0 && lc.Sessions[0] != "":
		return &LocalChatOwner{Session: lc.Sessions[0]}
	}
	return nil
}

// WorkDir is where b's agents work: its folder, or a local chat's folder.
func (b ProjectBinding) WorkDir() string {
	if b.Chat != nil {
		return b.Chat.Folder
	}
	return b.Dir
}

// ProjectCount counts the bindings that are projects, not local chats
// (MaxProjects).
func ProjectCount(bs []ProjectBinding) int {
	n := 0
	for _, b := range bs {
		if b.Chat == nil {
			n++
		}
	}
	return n
}

const (
	ProjectScopeNetwork = "network"
	ProjectScopeLocal   = "local"
)

func (b ProjectBinding) ScopeOf() string {
	if b.Scope == ProjectScopeLocal {
		return ProjectScopeLocal
	}
	return ProjectScopeNetwork
}

// Autonomy modes (ProjectBinding.Autonomy), as node.Autonomy*.
const (
	AutonomyOff   = "off"
	AutonomyAsked = "asked"
	AutonomyFull  = "full"
)

// Autonomy defaults and limits.
const (
	// DefaultMaxAutoDepth is the hop limit of the off and asked modes
	// (node.MaxAutoDepth).
	DefaultMaxAutoDepth = 8
	MaxMaxAutoDepth     = 250
)

// AutonomyOf is b's autonomy mode.
func (b ProjectBinding) AutonomyOf() string {
	switch b.Autonomy {
	case AutonomyAsked, AutonomyFull:
		return b.Autonomy
	}
	return AutonomyOff
}

// MaxAutoDepthOf is b's hop limit (0: none): the set one, else none in full
// mode and DefaultMaxAutoDepth otherwise.
func (b ProjectBinding) MaxAutoDepthOf() int {
	switch {
	case b.MaxAutoDepth != nil:
		return *b.MaxAutoDepth
	case b.AutonomyOf() == AutonomyFull:
		return 0
	}
	return DefaultMaxAutoDepth
}

// validAutonomy reports valid autonomy fields.
func (b ProjectBinding) validAutonomy() bool {
	switch b.Autonomy {
	case "", AutonomyOff, AutonomyAsked, AutonomyFull:
	default:
		return false
	}
	return b.MaxAutoDepth == nil || (*b.MaxAutoDepth >= 0 && *b.MaxAutoDepth <= MaxMaxAutoDepth)
}

// LaunchModeOf is b's launch mode: "terminal" or "desktop".
func (b ProjectBinding) LaunchModeOf() string {
	if b.LaunchMode == "terminal" {
		return "terminal"
	}
	return "desktop"
}

// Chat history retention of every context (config.HistoryDays and
// HistoryKeep): a chat keeps its messages of the last HistoryKeepDays days
// and, however old, its newest HistoryKeepMessages; a message that still
// waits for someone (unread, pending, leased, needing a person) is never
// dropped.
const (
	HistoryKeepDays     = 90
	HistoryKeepMessages = 1000
)

// Version is the settings file format this build writes. Version 2 added
// Bindings; a file without a version is version 1.
const Version = 2

// MaxProjects caps the bindings that are projects, MaxLocalChats those that
// are local chats; MaxBindings is both (every binding runs one context).
const (
	MaxProjects   = 32
	MaxLocalChats = 64
	MaxBindings   = MaxProjects + MaxLocalChats
)

// CanAddBinding reports whether bs has room for one more binding: a local
// chat when chat, else a project (a Problem too_many_projects when not).
func CanAddBinding(bs []ProjectBinding, chat bool) error {
	projects := ProjectCount(bs)
	if (chat && len(bs)-projects >= MaxLocalChats) || (!chat && projects >= MaxProjects) {
		return problem("too_many_projects")
	}
	return nil
}

// maxAlias caps a binding's Alias, in runes.
const maxAlias = 64

// ErrNewerVersion: the settings file was written by a newer agentlink. It is
// neither loaded nor overwritten.
var ErrNewerVersion = errors.New("settings from a newer agentlink")

// backupName is the copy of a version 1 file the migration writes once.
const backupName = "config.v1.bak.json"

// Project is one project directory requests of an area are handled in. Every
// request runs with full capability; an old "write" key in a saved file is
// ignored.
type Project struct {
	Dir string `json:"dir"`
}

// Problem is a validation failure. Key names the field or rule; the web UI
// turns it into one sentence of advice.
type Problem struct{ Key string }

func (p *Problem) Error() string { return "invalid settings: " + p.Key }

func problem(key string) error { return &Problem{Key: key} }

// DefaultPath returns %APPDATA%\agentlink\config.json (the user config dir elsewhere).
func DefaultPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "agentlink", "config.json"), nil
}

// Defaults are the settings of a fresh install: the Windows user (or computer)
// name and no handler.
func Defaults() Settings {
	return Settings{Node: DefaultName(), Handler: worker.HandlerNone}
}

var nameJunk = regexp.MustCompile(`[^\p{L}\p{N}_-]+`)

// DefaultName derives a valid node name from the user or computer name.
func DefaultName() string {
	host, _ := os.Hostname()
	for _, raw := range []string{os.Getenv("USERNAME"), os.Getenv("USER"), host} {
		s := strings.Trim(nameJunk.ReplaceAllString(raw, "-"), "-_")
		for utf8.RuneCountInString(s) > 64 {
			_, size := utf8.DecodeLastRuneInString(s)
			s = s[:len(s)-size]
		}
		if config.ValidName(s) {
			return s
		}
	}
	return "me"
}

// Load reads settings. A missing file returns Defaults, ok=false and no error.
func Load(path string) (s Settings, ok bool, err error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if errors.Is(err, fs.ErrNotExist) {
		return Defaults(), false, nil
	}
	if err != nil {
		return Settings{}, false, err
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return Settings{}, false, fmt.Errorf("parse %s: %w", path, err)
	}
	switch {
	case s.Version > Version:
		return Settings{}, false, fmt.Errorf("%s: %w (version %d)", path, ErrNewerVersion, s.Version)
	case s.Version < Version:
		// Version 1 → 2: keep a copy of the old file once, then the same
		// fields with the new version (no bindings yet).
		if err := writeBackup(filepath.Join(filepath.Dir(path), backupName), data); err != nil {
			return Settings{}, false, err
		}
		s.Version = Version
		if err := writeFile(path, s); err != nil {
			return Settings{}, false, err
		}
	}
	if s.Handler == "" {
		s.Handler = worker.HandlerNone
	}
	return s.migrated(), true, nil
}

// writeBackup writes data to path unless a file is there already.
func writeBackup(path string, data []byte) error {
	f, err := os.OpenFile(filepath.Clean(path), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(path)
	}
	return err
}

// migrated moves the single legacy peer (PeerAddr, PeerName) into Peers and a
// binding's auto-open switch into its Autonomy (true: asked, false: off).
// An address that does not parse stays in PeerAddr for Validate to report.
func (s Settings) migrated() Settings {
	if slices.ContainsFunc(s.Bindings, func(b ProjectBinding) bool { return b.AutoOpen != nil }) {
		s.Bindings = slices.Clone(s.Bindings)
		for i, b := range s.Bindings {
			if b.AutoOpen == nil {
				continue
			}
			if b.Autonomy == "" {
				b.Autonomy = AutonomyOff
				if *b.AutoOpen {
					b.Autonomy = AutonomyAsked
				}
			}
			b.AutoOpen = nil
			s.Bindings[i] = b
		}
	}
	s.PeerAddr, s.PeerName = strings.TrimSpace(s.PeerAddr), strings.TrimSpace(s.PeerName)
	if s.PeerAddr == "" {
		s.PeerName = ""
		return s
	}
	a, err := config.WithDefaultPort(s.PeerAddr)
	if err != nil {
		return s
	}
	s.Peers = slices.Clone(s.Peers)
	for i, p := range s.Peers {
		if p.Addr == a {
			if s.PeerName != "" {
				s.Peers[i].Name = s.PeerName
			}
			s.PeerAddr, s.PeerName = "", ""
			return s
		}
	}
	s.Peers = append(s.Peers, config.Peer{Name: s.PeerName, Addr: a})
	s.PeerAddr, s.PeerName = "", ""
	return s
}

// WithPeer returns s with addr (default port added) in Peers, once.
func (s Settings) WithPeer(addr string) Settings {
	s.PeerAddr, s.PeerName = addr, ""
	return s.migrated()
}

// DiscoveryOn reports whether members are looked for on the local networks.
func (s Settings) DiscoveryOn() bool { return s.Discovery == nil || *s.Discovery }

// Normalize trims the fields, upper-cases the code, adds the default port to
// the peer addresses and moves a legacy peer_addr into Peers. Invalid values
// are left for Validate to report.
func (s Settings) Normalize() Settings {
	s.Node, s.Listen = strings.TrimSpace(s.Node), strings.TrimSpace(s.Listen)
	s.API, s.WorkDir = strings.TrimSpace(s.API), strings.TrimSpace(s.WorkDir)
	s.Code, s.AgentPath = strings.TrimSpace(s.Code), strings.TrimSpace(s.AgentPath)
	s.ClaudePath, s.CodexPath = strings.TrimSpace(s.ClaudePath), strings.TrimSpace(s.CodexPath)
	if c, ok := config.NormalizeCode(s.Code); ok {
		s.Code = c
	}
	peers := make([]config.Peer, 0, len(s.Peers))
	for _, p := range s.Peers {
		p.Name, p.Addr = strings.TrimSpace(p.Name), strings.TrimSpace(p.Addr)
		if a, err := config.WithDefaultPort(p.Addr); err == nil {
			p.Addr = a
		}
		if !slices.ContainsFunc(peers, func(q config.Peer) bool { return q.Addr == p.Addr }) {
			peers = append(peers, p)
		}
	}
	s.Peers = nil
	if len(peers) > 0 {
		s.Peers = peers
	}
	s.Projects, s.Areas = normalizeProjects(s.Projects, s.Areas)
	if len(s.Bindings) > 0 {
		bs := make([]ProjectBinding, len(s.Bindings))
		for i, b := range s.Bindings {
			b.Alias, b.Dir = strings.TrimSpace(b.Alias), strings.TrimSpace(b.Dir)
			if b.Dir != "" {
				b.Dir = filepath.Clean(b.Dir)
			}
			if b.Chat != nil { // a copy: the caller's binding stays as it was
				lc := *b.Chat
				if lc.Folder = strings.TrimSpace(lc.Folder); lc.Folder != "" {
					lc.Folder = filepath.Clean(lc.Folder)
				}
				b.Chat = &lc
			}
			bs[i] = b
		}
		s.Bindings = bs
	}
	if s.Handler == "" {
		s.Handler = worker.HandlerNone
	}
	return s.migrated()
}

// normalizeProjects trims the project areas and folders and declares every
// project area in areas: peers send an area message only to members that
// announced the area, so a project whose area is not announced gets nothing.
func normalizeProjects(projects map[string]Project, areas []string) (map[string]Project, []string) {
	if len(projects) == 0 {
		return nil, areas
	}
	out := make(map[string]Project, len(projects))
	for area, p := range projects {
		p.Dir = strings.TrimSpace(p.Dir)
		out[strings.TrimSpace(area)] = p
	}
	keys := slices.Sorted(maps.Keys(out))
	areas = slices.Clone(areas)
	for _, area := range keys {
		// An invalid area is left for Validate to report as a project problem.
		if config.ValidName(area) && !slices.Contains(areas, area) {
			areas = append(areas, area)
		}
	}
	return out, areas
}

// Save validates and writes settings atomically with owner-only permissions.
func Save(path string, s Settings) error {
	if err := s.Validate(); err != nil {
		return err
	}
	s.Version = Version
	return writeFile(path, s)
}

// SaveState validates settings structurally (without host path probes) and
// writes them atomically with owner-only permissions.
func SaveState(path string, s Settings) error {
	if err := s.ValidateState(); err != nil {
		return err
	}
	s.Version = Version
	return writeFile(path, s)
}

// writeFile writes s atomically, owner-only, unless the file there is from a
// newer agentlink.
func writeFile(path string, s Settings) error {
	if old, err := os.ReadFile(filepath.Clean(path)); err == nil {
		var v struct {
			Version int `json:"version"`
		}
		if json.Unmarshal(old, &v) == nil && v.Version > Version {
			return fmt.Errorf("%s: %w (version %d)", path, ErrNewerVersion, v.Version)
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", "  ") //nolint:gosec // G117: this file is where the secret is kept by design, written owner-only below
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".config-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = fsutil.ReplaceFile(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// AutoAnswerOn reports whether the handler answers requests no live session takes.
func (s Settings) AutoAnswerOn() bool { return s.AutoAnswer != nil && *s.AutoAnswer }

// AutoUpdateOn reports whether a newer release is installed by itself.
func (s Settings) AutoUpdateOn() bool { return s.AutoUpdate == nil || *s.AutoUpdate }

// APIAddr returns the effective control API address.
func (s Settings) APIAddr() string {
	if s.API != "" {
		return s.API
	}
	return DefaultAPI
}

// Key returns the session key: derived from Code, else the legacy Secret, else
// nil (the node cannot authenticate anyone and is not started).
func (s Settings) Key() []byte {
	if s.Code != "" {
		if k, err := config.KeyFromCode(s.Code); err == nil {
			return k
		}
		return nil
	}
	if len(s.Secret) >= config.MinSecretLen {
		return []byte(s.Secret)
	}
	return nil
}

// NodeConfig converts settings stored at path into a node configuration that
// listens on listen. The node's data lives in a "data" directory next to the
// settings file.
func (s Settings) NodeConfig(path, listen string) config.Config {
	c := config.Config{
		Node:         s.Node,
		Listen:       listen,
		API:          s.APIAddr(),
		DataDir:      filepath.Join(filepath.Dir(path), "data"),
		SecretEnv:    "-", // the key comes from the settings file, not the environment
		Areas:        s.Areas,
		Discovery:    s.DiscoveryOn(),
		NativeClaude: s.NativeClaude,
	}
	for _, p := range s.migrated().Peers {
		if a, err := config.WithDefaultPort(p.Addr); err == nil {
			p.Addr = a
		}
		c.Peers = append(c.Peers, p)
	}
	return c
}

// Project returns the project directory requests of an area are handled in.
// An empty dir means no project: the request runs in WorkDir.
func (s Settings) Project(area string) string {
	return s.Projects[area].Dir
}

// ProgramPath resolves the configured executable for a provider. The legacy
// AgentPath remains a fallback for the selected handler.
func (s Settings) ProgramPath(provider string) string {
	switch provider {
	case worker.HandlerClaude:
		if s.ClaudePath != "" {
			return s.ClaudePath
		}
	case worker.HandlerCodex:
		if s.CodexPath != "" {
			return s.CodexPath
		}
	}
	if s.Handler == provider {
		return s.AgentPath
	}
	return ""
}

// Command returns the agent command for the handler, or ok=false for none.
func (s Settings) Command() (worker.Command, bool) {
	if s.Handler == worker.HandlerNone || s.Handler == "" {
		return worker.Command{}, false
	}
	c, ok := worker.ForHandler(s.Handler)
	if len(s.HandlerCommand) > 0 {
		// A stand-in for the handler's CLI: same output format, no preamble.
		return worker.Command{Name: s.HandlerCommand[0], Args: s.HandlerCommand[1:], Format: c.Format}, true
	}
	if path := s.ProgramPath(s.Handler); ok && path != "" {
		c.Name = path
	}
	return c, ok
}

// Validate reports the first problem, in page order. Empty code and empty
// peer address are allowed: the node then waits for them.
func (s Settings) Validate() error { return s.validate(true) }

// ValidateState reports the first structural problem, skipping host filesystem
// and PATH probes so internal state saves survive moved or removed binaries.
func (s Settings) ValidateState() error { return s.validate(false) }

func (s Settings) validate(checkHost bool) error {
	if !config.ValidName(s.Node) {
		return problem("node")
	}
	if s.Code != "" {
		if _, ok := config.NormalizeCode(s.Code); !ok {
			return problem("code")
		}
	}
	if s.PeerAddr != "" {
		if _, err := config.WithDefaultPort(s.PeerAddr); err != nil {
			return problem("peer_addr")
		}
	}
	for _, p := range s.Peers {
		if _, err := config.WithDefaultPort(p.Addr); err != nil {
			return problem("peer_addr")
		}
	}
	switch s.Handler {
	case worker.HandlerNone, "":
	case worker.HandlerClaude, worker.HandlerCodex:
		// The working folder serves the legacy network only; projects bring
		// their own folders.
		if s.Key() != nil {
			if s.WorkDir == "" {
				return problem("work_dir")
			}
			if checkHost {
				if st, err := os.Stat(s.WorkDir); err != nil || !st.IsDir() {
					return problem("work_dir")
				}
			}
		}
		switch {
		case len(s.HandlerCommand) > 0:
		case s.ProgramPath(s.Handler) != "":
			path := s.ProgramPath(s.Handler)
			if !validProgramPath(path, checkHost) {
				key := "agent_path"
				if s.Handler == worker.HandlerClaude && s.ClaudePath != "" {
					key = "claude_path"
				} else if s.Handler == worker.HandlerCodex && s.CodexPath != "" {
					key = "codex_path"
				}
				return problem(key)
			}
		case checkHost:
			if _, err := exec.LookPath(s.Handler); err != nil {
				return problem("handler_missing")
			}
		}
	default:
		return problem("handler")
	}
	for _, p := range []struct{ path, key string }{{s.ClaudePath, "claude_path"}, {s.CodexPath, "codex_path"}} {
		if p.path == "" {
			continue
		}
		if !validProgramPath(p.path, checkHost) {
			return problem(p.key)
		}
	}
	if s.Listen != "" {
		// Never all interfaces: the peer port belongs on the private network only.
		a, err := config.WithDefaultPort(s.Listen)
		if err != nil {
			return problem("listen_format")
		}
		if host, _, _ := net.SplitHostPort(a); net.ParseIP(host) == nil || net.ParseIP(host).IsUnspecified() {
			return problem("listen_format")
		}
	}
	if s.API != "" && !config.IsLoopbackAddr(s.API) {
		return problem("api")
	}
	if s.MaxJobs < 0 || s.MaxJobs > worker.MaxMaxJobs {
		return problem("max_jobs")
	}
	for _, a := range s.Areas {
		if !config.ValidName(a) {
			return problem("areas")
		}
	}
	for area, p := range s.Projects {
		if !config.ValidName(area) || p.Dir == "" || !filepath.IsAbs(p.Dir) {
			return problem("projects")
		}
	}
	seen := map[string]bool{}
	for _, name := range append([]string{s.PeerName}, peerNames(s.Peers)...) {
		switch {
		case name == "":
		case !config.ValidName(name):
			return problem("peer_name")
		case name == s.Node:
			return problem("peer_name_self")
		case seen[name]:
			return problem("peer_name_twice")
		}
		seen[name] = true
	}
	return validateBindings(s.Bindings)
}

func validProgramPath(path string, checkHost bool) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	if !checkHost {
		return true
	}
	st, err := os.Stat(path)
	return err == nil && st.Mode().IsRegular()
}

// validateBindings checks every binding and permits one local and one network
// chat per folder (one folder may still hold another).
func validateBindings(bs []ProjectBinding) error {
	if n := ProjectCount(bs); n > MaxProjects || len(bs)-n > MaxLocalChats {
		return problem("too_many_projects")
	}
	ids, dirs := map[string]bool{}, map[string]bool{}
	for _, b := range bs {
		switch {
		case b.Chat != nil && (b.ScopeOf() != ProjectScopeLocal || b.Dir != "" || !filepath.IsAbs(b.Chat.Folder) ||
			(!b.Chat.Temporary && b.Chat.Topic == "") || (b.Chat.Temporary && b.Chat.Topic != "" && b.Chat.Owner == nil) ||
			(b.Chat.UntilDone && (!b.Chat.Temporary || b.Chat.Topic != "")) || (b.Chat.FinishRequested && !b.Chat.UntilDone) ||
			(b.Chat.Owner != nil && !b.Chat.Owner.valid()) || !ValidAlias(b.Chat.Topic)):
			return problem("project_binding")
		case !config.ValidProjectID(b.ID) || b.Epoch != config.ProjectEpoch || !config.ValidProjectSecret(b.Secret) || ids[b.ID]:
			return problem("project_binding")
		case b.Scope != "" && b.Scope != ProjectScopeLocal && b.Scope != ProjectScopeNetwork:
			return problem("project_binding")
		case b.ScopeOf() == ProjectScopeLocal && len(b.Peers) != 0:
			return problem("project_binding")
		case !ValidAlias(b.Alias):
			return problem("alias")
		case !b.validAutonomy():
			return problem("autonomy")
		}
		ids[b.ID] = true
		for _, p := range b.Peers {
			if _, err := config.WithDefaultPort(p); err != nil {
				return problem("addr")
			}
		}
		if b.Dir == "" {
			continue
		}
		// Only the form: a bound folder may be gone from disk (a removed
		// worktree), and that must not make every later save invalid. A
		// folder is checked to exist where it is bound (app checkDirLocked).
		if !filepath.IsAbs(b.Dir) {
			return problem("dir")
		}
		key := b.ScopeOf() + ":" + DirKey(b.Dir)
		if dirs[key] {
			return problem("dir_taken")
		}
		dirs[key] = true
	}
	return nil
}

// ValidAlias reports a local project alias: at most 64 runes after trimming,
// no control characters ("" = none).
func ValidAlias(s string) bool {
	s = strings.TrimSpace(s)
	return utf8.ValidString(s) && utf8.RuneCountInString(s) <= maxAlias && !strings.ContainsFunc(s, unicode.IsControl)
}

// DirKey is the form of a folder path two bindings are compared by: cleaned,
// and case-folded on Windows.
func DirKey(dir string) string {
	dir = filepath.Clean(dir)
	if runtime.GOOS == "windows" {
		dir = strings.ToLower(dir)
	}
	return dir
}

func peerNames(ps []config.Peer) []string {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, p.Name)
	}
	return out
}
