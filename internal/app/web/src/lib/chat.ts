// Pure chat helpers shared by the chat list, the open chat and the toasts.
import { fmt, t } from './runtime'
import { clock, when } from './time'
import type { AppSettings, ChatInfo, ChatMember, ChatMessage, Delivery, Job, ProjectView, Session } from '@/types'

// A message within GROUP_MS of the previous one by the same author continues it
// without repeating the author line.
export const GROUP_MS = 5 * 60 * 1000

export function others(info: ChatInfo | null | undefined, self: string): string[] {
  return (info?.participants || []).filter((name) => name !== self)
}

// chatName names a chat in lists and its header. A project has one chat, so
// its chat goes by the project's name (an archived one adds when it began);
// projectName is that name, empty for the network from before projects.
export function chatName(info: ChatInfo | null | undefined, self: string, projectName = ''): string {
  if (!info) return ''
  if (info.legacy && info.peer) return info.peer
  if (projectName && info.project !== 'legacy') {
    const began = info.archived ? clock(info.created_at) : ''
    return began ? projectName + ' · ' + began : projectName
  }
  const names = others(info, self)
  return names.length ? names.join(', ') : self
}

export function authorName(name: string, self: string): string { return name === self ? t("inbox.you") : name }
// genitiveName is authorName after "для"/"от": "вас" for this node.
export function genitiveName(name: string, self: string): string { return name === self ? t("inbox.you.gen") : name }

// A person and their agent write from the same node; author_kind tells them
// apart. A message of an old peer has no kind and counts as the person's.
export function isAgent(m: ChatMessage): boolean { return m.author_kind === 'agent' || m.author_kind === 'worker' }
export function agentAuthorName(name: string, self: string): string {
  return name === self ? t("inbox.author.own_agent") : fmt("inbox.author.agent", { name })
}
// A local agent (seat) names itself: "Morgott · Codex".
export function providerName(p: string | undefined): string { return p === 'codex' ? 'Codex' : p === 'claude' ? 'Claude' : p === 'agy' ? 'Gemini' : p || '' }
// modelText is what wrote m («gpt-5.5 · high»), "" when its agent did not report it.
export function modelText(m: ChatMessage | undefined): string { return [m?.agent?.model, m?.agent?.effort].filter(Boolean).join(' · ') }
// seatName is the local agent (seat) that wrote m, "" for anyone else.
export function seatName(m: ChatMessage): string { return m.agent?.label || providerName(m.agent?.provider) }
export function authorLabel(m: ChatMessage, self: string): string {
  if (seatName(m)) return m.from + ' · ' + seatName(m)
  return isAgent(m) ? agentAuthorName(m.from, self) : authorName(m.from, self)
}

// authorTitle heads a message: the author's nickname or name (yours too), with
// its local agent's label for a seat («Morgott · Codex»); an icon beside it
// tells a person from an agent. In a local chat every agent is this member's,
// so there its label stands alone («Codex»).
export function authorTitle(m: ChatMessage, display = '', local = false): string {
  const who = display || m.from
  const seat = seatName(m)
  return !seat ? who : local ? seat : who + ' · ' + seat
}

// CHAT_COLORS are the member colors (styles.css --who-<name>, the Go
// node.ChatColors): a member picks its own, else its name derives one, the
// same on every computer. A member's agents write in its color too.
export const CHAT_COLORS = ['blue', 'violet', 'pink', 'red', 'orange', 'amber', 'green', 'teal'] as const
export function whoIndex(name: string): number {
  let hash = 0
  for (const ch of String(name)) hash = (hash * 31 + ch.codePointAt(0)!) >>> 0
  return hash % CHAT_COLORS.length
}
// whoName is the color of a member: its own choice when known, else derived.
export function whoName(name: string, own = ''): string {
  return (CHAT_COLORS as readonly string[]).includes(own) ? own : CHAT_COLORS[whoIndex(name)]!
}
export function whoColor(name: string, own = ''): string { return 'var(--who-' + whoName(name, own) + ')' }

// seatColors gives each agent (seat id) of a local chat its own color: the one
// its id derives, else the next free one; the owner's own is taken. An agent
// added later changes no earlier one. Past the palette, colors repeat.
export function seatColors(ids: string[], owner: string): Map<string, string> {
  const taken = new Set([owner])
  const out = new Map<string, string>()
  for (const id of ids) {
    if (out.has(id)) continue
    const at = whoIndex(id)
    const name = [...CHAT_COLORS.slice(at), ...CHAT_COLORS.slice(0, at)].find((c) => !taken.has(c)) || CHAT_COLORS[at]!
    taken.add(name)
    out.set(id, 'var(--who-' + name + ')')
  }
  return out
}

// --- the project's dot: how many computers have an agent session open ---

export interface ProjectDot { cls: 'none' | 'one' | 'many'; label: string }

// projectTitle is how a project is named on screen: its display name; a
// project without one yet is connecting, or says what keeps it from working.
export function projectTitle(p: ProjectView | null | undefined): string {
  if (p?.display) return p.display
  if (p?.problem) return t('project.problem.' + p.problem)
  return t('projects.connecting')
}

// projectDot: grey with no agent session open anywhere in the project, yellow
// with one computer, green with two or more different computers (this one
// counts too). Its tooltip names them and who is online.
export function projectDot(p: ProjectView, self: string): ProjectDot {
  const withAgent = (p.members || []).filter((m) => m.agent && (m.self || m.online)).map((m) => (m.self ? fmt("projects.dot.you", { name: m.name || self }) : m.name))
  const n = p.agents ?? withAgent.length
  const cls = n >= 2 ? 'many' : n === 1 ? 'one' : 'none'
  const head = n >= 2 ? fmt("projects.dot.many", { n, names: withAgent.join(', ') })
    : n === 1 ? fmt("projects.dot.one", { names: withAgent.join(', ') }) : t("projects.dot.none")
  const lines = [head, fmt("projects.online", { online: p.online, total: p.total })]
  if (p.state === 'error' && p.problem) lines.push(t("project.problem." + p.problem))
  return { cls, label: lines.join('\n') }
}

export { clock, when }


export function preview(text: string | undefined, limit: number): string {
  const chars = Array.from(String(text || '').replace(/\s+/g, ' ').trim())
  return chars.slice(0, limit).join('') + (chars.length > limit ? '…' : '')
}

// --- live activity text, shared by the chat list and the open chat ---

export function activityText(job: Job): string {
  if (job.stale) return t("inbox.activity.stale")
  if (job.job_status === 'queued') return t("inbox.activity.queued")
  const info = job.activity_info
  const text = info?.text || job.activity || ''
  const typeKey = info?.type ? "inbox.activity.type." + info.type : ''
  const verb = typeKey && t(typeKey) !== typeKey ? t(typeKey) : ''
  // A step that only names its type ("thinking") reads as the verb alone; a
  // text that already starts with a verb (session hooks send «думает»,
  // «правит x.go», and older ones «читает сообщения» as type thinking) is
  // shown as it is, never with a second verb.
  if (!verb || !text) return verb || text || t("inbox.activity.working")
  const lower = text.toLowerCase()
  if (lower === info!.type!.toLowerCase()) return verb
  const first = lower.split(/[\s:]/, 1)[0]!
  if (activityVerbs().includes(first)) return text
  return verb + ' ' + text
}

// The verbs an activity text can start with: every type's, and the ones the
// session hooks write («запускает go», «работает: X»).
const ACTIVITY_TYPES = ['thinking', 'edit', 'command', 'read', 'search', 'tool']
const HOOK_VERBS = ['думает', 'читает', 'правит', 'запускает', 'ищет', 'работает', 'готово']
function activityVerbs(): string[] {
  const out = [...HOOK_VERBS]
  for (const type of ACTIVITY_TYPES) {
    const key = "inbox.activity.type." + type, verb = t(key)
    if (verb !== key) out.push(verb.toLowerCase())
  }
  return out
}

// ACTIVITY_EXPIRE_MS matches the node's ActivityExpire: a running job not
// heard of for this long is over as far as anyone can tell.
export const ACTIVITY_EXPIRE_MS = 10 * 60 * 1000

// liveJobs drops the running jobs gone quiet past ACTIVITY_EXPIRE_MS by now,
// by heard_at (this computer's clock; updated_at is the author's, maybe off).
export function liveJobs(jobs: Job[] | undefined, now: number): Job[] {
  return (jobs || []).filter((job) => {
    if (job.job_status !== 'running') return true
    const heard = Date.parse(job.heard_at || '')
    return Number.isNaN(heard) || now - heard < ACTIVITY_EXPIRE_MS
  })
}

// --- agent tree: one main agent per session, its subagents under it ---

// CONCURRENT_MS: a member's session other than its latest one shows only while
// heard of this recently, so an older session's leftover jobs make no row.
export const CONCURRENT_MS = 2 * 60 * 1000

export interface SubAgent { key: string; label: string; job: Job }
// SessionGroup: one session of a member: its latest main job (none when only its
// subagents were heard of), its subagents (latest job each) and its last news.
export interface SessionGroup { session: string; job?: Job; subs: SubAgent[]; at: number }

function jobTime(job: Job): number {
  const at = Date.parse(job.heard_at || job.updated_at || '')
  return Number.isNaN(at) ? 0 : at
}
function newer(old: Job | undefined, job: Job): boolean { return !old || jobTime(job) >= jobTime(old) }

// agentTree folds a member's live jobs into its agents: the jobs of one session
// collapse into one main agent, a subagent (role "subagent") nests under its
// parent session by agent id. A job without a role is a main agent's. The
// latest session always shows; another only while it is concurrently active.
export function agentTree(jobs: Job[] | undefined, now: number): SessionGroup[] {
  const live = liveJobs(jobs, now)
  const groups = new Map<string, SessionGroup>()
  const group = (session: string) => {
    let g = groups.get(session)
    if (!g) groups.set(session, g = { session, subs: [], at: 0 })
    return g
  }
  for (const job of live) {
    if (job.activity_info?.role === 'subagent') continue
    const g = group(job.activity_info?.session || '')
    if (newer(g.job, job)) g.job = job
  }
  for (const job of live) {
    const info = job.activity_info
    if (info?.role !== 'subagent') continue
    // The parent's full session id starts with the short one its main reports.
    const parent = info.parent_session || ''
    const known = [...groups.keys()].find((s) => s && parent.startsWith(s))
    const g = group(info.session || known || parent)
    const key = info.agent_id || info.label || ''
    const entry = { key, label: info.label || '', job }
    const at = g.subs.findIndex((s) => s.key === key)
    if (at < 0) g.subs.push(entry)
    else if (newer(g.subs[at]!.job, job)) g.subs[at] = entry
  }
  for (const g of groups.values()) g.at = Math.max(g.job ? jobTime(g.job) : 0, ...g.subs.map((s) => jobTime(s.job)))
  const all = [...groups.values()].sort((a, b) => b.at - a.at)
  return all.filter((g, i) => i === 0 || concurrent(g, now))
}

function concurrent(g: SessionGroup, now: number): boolean {
  if (g.job?.job_status === 'queued') return true
  if (g.job?.stale && !g.subs.length) return false
  return !g.at || now - g.at < CONCURRENT_MS
}

// groupAgent names a main agent: with its session when the member shows more
// than one, and with its label when its hook gives one.
function groupAgent(name: string, self: string, g: SessionGroup, several: boolean): string {
  const notes = [several ? g.session : '', g.job?.activity_info?.label || ''].filter(Boolean)
  return agentAuthorName(name, self) + (notes.length ? ' (' + notes.join(', ') + ')' : '')
}
function groupText(g: SessionGroup): string { return g.job ? activityText(g.job) : t("inbox.activity.working") }

// workingLines: what a chat's agents do at now; a job expired by then is gone.
export function workingLines(chat: ChatInfo, self: string, now: number): string[] {
  const out: string[] = []
  for (const m of chat.members || []) {
    const groups = agentTree(m.jobs, now)
    for (const g of groups) out.push(groupAgent(m.name, self, g, groups.length > 1) + ' ' + groupText(g))
  }
  return out
}

export type MemberState = 'on' | 'old' | 'away'
export function memberState(member: ChatMember): MemberState {
  return member.self || member.connected ? (member.compatible ? 'on' : 'old') : 'away'
}

// localArea is the session area a chat's messages reach on this computer: an
// area without a project folder here goes to the working folder ("").
export function localArea(area: string, settings: AppSettings | null): string {
  const projects = settings?.projects || {}
  return area && Object.prototype.hasOwnProperty.call(projects, area) ? area : ''
}

// chatSessionList: the agent sessions on this computer a chat's messages reach,
// those of its project and, in the legacy network, of its area.
export function chatSessionList(info: ChatInfo | null, sessions: Session[] | null, settings: AppSettings | null): Session[] {
  const project = info?.project || ''
  const area = project === 'legacy' ? localArea(info?.area || '', settings) : ''
  return (Array.isArray(sessions) ? sessions : []).filter((s) => (s.project || '') === project && (s.area || '') === area)
}

// --- delivery ticks ---

export type TickState = 'queued' | 'delivered' | 'read' | 'held'
export interface Tick { state: TickState; label: string }

// The recipient's progress; answered reads as read (the reply itself shows).
const TICK_RANK: Record<string, number> = { queued: 0, delivered: 1, read: 2 }
export function tickState(d: Delivery): 'queued' | 'delivered' | 'read' {
  if (d.state === 'answered' || d.state === 'read') return 'read'
  if (d.state === 'delivered' || d.state === 'queued') return d.state
  return d.status === 'sent' ? 'delivered' : 'queued'
}

// attemptText: what the recipient's node reported doing to get an unread
// message seen (its latest delivery attempt), '' when nothing or once read.
export function attemptText(d: Delivery): string {
  if (!d.attempt || tickState(d) === 'read') return ''
  const [event, reason] = d.attempt.split(':', 2)
  if (event === 'launch_failed') return fmt("inbox.attempt.launch_failed", { reason: reason || '?' })
  if (event === 'held') {
    return HOLDS.includes(reason!) ? t("inbox.attempt.held." + reason) : fmt("inbox.attempt.held", { reason: reason || '?' })
  }
  return ATTEMPTS.includes(event!) ? t("inbox.attempt." + event) : ''
}
const ATTEMPTS = ['wake_requested', 'woken_confirmed', 'launch_requested', 'launch_confirmed', 'needs_human']
// HOLDS: the reasons of held:<reason> (node.Hold*) with a text of their own.
const HOLDS = ['stopped', 'autonomy_off', 'next_event', 'busy_turn', 'wake_unfetched']

// attemptFailed: the recipient's node gave up getting the message seen, or
// holds it (it could not open a session, the chain is paused, or the owner's
// settings keep anything from waking): a person must act.
export function attemptFailed(d: Delivery): boolean {
  return tickState(d) !== 'read' && !!d.attempt &&
    (d.attempt.startsWith('launch_failed:') || d.attempt.startsWith('held:') || d.attempt === 'needs_human')
}

// holdsFor lists the participants that were asked message id but will not
// answer it automatically, with why (their node's text); such a hold is idle.
export function holdsFor(info: ChatInfo | null, id: string): { name: string; text: string }[] {
  const out: { name: string; text: string }[] = []
  for (const member of info?.members || []) {
    for (const job of member.held || []) if (job.reply_to === id) out.push({ name: member.name, text: job.activity || t("inbox.hold.unknown") })
  }
  return out
}

// ticksFor is the tick of an own message: the lowest state across its
// recipients, or a hold «!» with the reason. Null when there is nothing to show.
export function ticksFor(m: ChatMessage, info: ChatInfo | null): Tick | null {
  if (m.direction !== 'out' || m.kind) return null
  const holds = holdsFor(info, m.id)
  const failed = m.job_status === 'failed' && !!m.reply_to
  if (m.held || holds.length || failed) {
    const lines = holds.map((h) => h.name + ': ' + h.text)
    if (m.held) lines.unshift(t("inbox.held"))
    if (failed) lines.unshift(t("inbox.failed"))
    return { state: 'held', label: lines.join('\n') }
  }
  const delivery = m.delivery || []
  // A person's own message (not one for their seats) is also for this
  // computer's agents, as information: whether one has read it is a tick too.
  const local = !!m.own_human && !(m.ask_seats || []).length
  if (!delivery.length && !local) return null
  let lowest: 'queued' | 'delivered' | 'read' = 'read'
  const lines = delivery.map((d) => {
    const state = tickState(d)
    if (TICK_RANK[state]! < TICK_RANK[lowest]!) lowest = state
    const word = t("inbox.tick." + (d.state === 'answered' ? 'answered' : state))
    const attempt = attemptText(d)
    return d.peer + ': ' + word + (state === 'read' && d.at ? ' ' + clock(d.at) : '') + (attempt ? ' — ' + attempt : '')
  })
  if (local) {
    if (m.unread && TICK_RANK.delivered! < TICK_RANK[lowest]!) lowest = 'delivered'
    lines.push(t(m.unread ? "inbox.tick.agent_unread" : "inbox.tick.agent_read"))
  }
  // A recipient whose node gave up shows «!», not a quiet delivered tick.
  const state: TickState = delivery.some(attemptFailed) ? 'held' : lowest
  return { state, label: lines.length === 1 ? lines[0]! : lines.join('\n') }
}

// messageTick: an own message's delivery tick; on an incoming one whether an
// agent session of this computer has read it (acknowledged it, or the worker
// took it): a person only looking at the chat does not count. A held one
// shows why it waits.
export function messageTick(m: ChatMessage, info: ChatInfo | null): Tick | null {
  if (m.direction === 'out') return ticksFor(m, info)
  if (m.held) return { state: 'held', label: t("inbox.held") }
  if (m.kind || !info || info.legacy) return null
  return m.unread ? { state: 'delivered', label: t("inbox.tick.agent_unread") } : { state: 'read', label: t("inbox.tick.agent_read") }
}

// continues: m follows prev by the same author and kind, soon after.
export function continues(prev: ChatMessage | undefined, m: ChatMessage): boolean {
  if (!prev || prev.kind || m.kind || prev.from !== m.from || isAgent(prev) !== isAgent(m) || m.reply_to) return false
  if ((prev.agent?.seat || prev.agent?.provider || '') !== (m.agent?.seat || m.agent?.provider || '')) return false
  const gap = Date.parse(m.created_at) - Date.parse(prev.created_at)
  return gap >= 0 && gap < GROUP_MS
}

// --- live activity lines under the open chat ---

export interface ActivityLine {
  key: string
  cls: 'running' | 'queued' | 'stale' | 'waiting' | 'presence' | 'idle'
  name: string
  who: string
  text: string
  // since: when the job's request (or the wait) began; heard: the job's last
  // news (running and stale lines), which is what their time shows.
  since: string
  heard?: string
  // children: a main agent's subagents, one line each.
  children?: ActivityLine[]
}

function jobStart(job: Job, messages: ChatMessage[]): string {
  const request = messages.find((m) => m.id === job.reply_to)
  return request?.created_at || job.activity_info?.started_at || job.updated_at || ''
}

// waitingLine: this computer's agent has unread messages of the chat but runs
// nothing for them — say why, so a silent chat is never a mystery.
export function waitingLine(info: ChatInfo | null, messages: ChatMessage[], self: string, sessions: Session[], settings: AppSettings | null, now = Date.now()) {
  if (!info || info.closed || info.legacy) return null
  const mine = (info.members || []).find((m) => m.self)
  if (liveJobs(mine?.jobs, now).length) return null
  const pending = messages.filter((m) => m.unread && m.direction === 'in' && !m.kind)
  if (!pending.length) return null
  let key = ''
  if (sessions.length && sessions.every((s) => s.wake !== 'rewake' && s.wake !== 'queue')) key = "inbox.activity.waiting_session"
  else if (!sessions.length && !settings?.auto_answer) key = "inbox.activity.no_session"
  if (!key) return null
  return { name: self, text: t(key), since: pending[0]!.created_at }
}

// presenceLines: for every recipient of the last own message that has it but
// has not read it yet, what its node says of its session there — so the
// sender knows whether it is read at once or waits. Offline: the tick says it.
const PRESENCE_KEY: Record<string, string> = { rewake: "inbox.presence.rewake", queue: "inbox.presence.queue", 'next-event': "inbox.presence.next_event" }
export function presenceLines(info: ChatInfo | null, messages: ChatMessage[], now = Date.now()): { name: string; text: string }[] {
  if (!info || info.closed || info.legacy) return []
  const last = [...messages].reverse().find((m) => m.direction === 'out' && !m.kind)
  if (!last) return []
  const out: { name: string; text: string }[] = []
  for (const d of last.delivery || []) {
    if (tickState(d) !== 'delivered') continue
    const member = (info.members || []).find((m) => !m.self && m.name === d.peer)
    if (member && liveJobs(member.jobs, now).length) continue
    // What its node reported doing about the message says more than presence.
    const attempt = attemptText(d)
    if (attempt) {
      out.push({ name: d.peer, text: attempt })
      continue
    }
    const p = member?.connected ? member.presence : null
    if (!p) continue
    const key = PRESENCE_KEY[p.session || ''] || (p.auto_answer ? "inbox.presence.worker" : "inbox.presence.none")
    out.push({ name: d.peer, text: t(key) })
  }
  return out
}

export function activityLines(info: ChatInfo | null, messages: ChatMessage[], self: string, sessions: Session[], settings: AppSettings | null, now = Date.now()): ActivityLine[] {
  const rows: ActivityLine[] = []
  const line = (job: Job, key: string, name: string, who: string, text: string): ActivityLine => {
    const queued = job.job_status === 'queued'
    return {
      key, cls: job.stale ? 'stale' : queued ? 'queued' : 'running', name, who, text, since: jobStart(job, messages),
      heard: queued ? undefined : job.heard_at || job.updated_at,
    }
  }
  for (const member of info?.members || []) {
    const groups = agentTree(member.jobs, now)
    for (const g of groups) {
      const key = member.name + '\n' + g.session
      // A session heard of only through its subagents times by the latest one.
      const lead = g.job || [...g.subs].sort((a, b) => jobTime(b.job) - jobTime(a.job))[0]!.job
      const row = line(lead, key, member.name, groupAgent(member.name, self, g, groups.length > 1), groupText(g))
      if (g.subs.length) {
        row.children = g.subs.map((s) => line(s.job, key + '\n' + s.key, member.name, s.label || t("inbox.activity.subagent"), activityText(s.job)))
      }
      rows.push(row)
    }
  }
  const waiting = waitingLine(info, messages, self, sessions, settings, now)
  if (waiting) rows.push({ key: '\nwaiting', cls: 'waiting', name: waiting.name, who: agentAuthorName(waiting.name, self), text: waiting.text, since: waiting.since })
  for (const line of presenceLines(info, messages, now)) {
    rows.push({ key: '\npresence\n' + line.name, cls: 'presence', name: line.name, who: line.name + ':', text: line.text, since: '' })
  }
  return rows
}

// keepLastKnown: a member still connected whose agent has no line now keeps
// its last running line, idle, as «последнее: …» with its age, so a finished
// job's row never just vanishes. memory is the view's own, across refreshes.
export function keepLastKnown(rows: ActivityLine[], info: ChatInfo | null, memory: Map<string, ActivityLine>): ActivityLine[] {
  const idle: ActivityLine[] = []
  for (const member of info?.members || []) {
    const key = info!.id + '\n' + member.name
    if (memberState(member) === 'away') { memory.delete(key); continue }
    const mine = rows.filter((r) => r.name === member.name && (r.cls === 'running' || r.cls === 'queued' || r.cls === 'stale'))
    const running = mine.find((r) => r.cls === 'running')
    if (running) { memory.set(key, running); continue }
    const last = memory.get(key)
    if (!last || mine.length) continue
    idle.push({
      key: last.key + '\nidle', cls: 'idle', name: last.name, who: last.who,
      text: fmt("inbox.activity.last", { text: last.text }), since: last.since, heard: last.heard,
    })
  }
  const at = rows.findIndex((r) => r.cls === 'waiting' || r.cls === 'presence')
  const out = [...rows]
  out.splice(at < 0 ? out.length : at, 0, ...idle)
  return out
}

// legacyPeerOld: the legacy chat's peer is connected without chats, so it
// cannot take part in closing it either.
export function legacyPeerOld(info: ChatInfo): boolean {
  return (info.members || []).some((m) => !m.self && m.connected && !m.compatible)
}

// isNews: the chat's last message is one the person has to notice (its badge
// and its toast): it came in, or a local agent wrote it in a shared local chat
// (shared: isShared of its project), where every message is this node's own.
export function isNews(chat: ChatInfo, shared: boolean): boolean {
  const last = chat.last_message
  return !!last && (last.direction === 'in' || (shared && isAgent(last)))
}

// unread: the chat has news after the read cursor, and is not the one on screen.
export function isUnread(chat: ChatInfo, open: boolean, read: number, shared: boolean): boolean {
  return isNews(chat, shared) && !open && (chat.last_seq || 0) > read
}
