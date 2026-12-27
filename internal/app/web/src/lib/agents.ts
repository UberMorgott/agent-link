// The agents popover's rows: one per agent of a member (node.AgentStatus),
// each as who it is («Мой Codex», «KPECTIK · Claude 2»), what it does now
// («пишет код · 3 субагента») and since when. Older peers send per-provider
// counts alone: one row per member then («2 агента Codex · на связи») with a
// note to update it.

import { clock, providerName as knownProvider } from '@/lib/chat'
import { fmt, t } from '@/lib/runtime'
import type { AgentCounts, AgentStatus, SeatView } from '@/types'

// AGENT_STATUS_VERSION: the first app release whose node reports its agents one
// by one (node.CapAgentStatus, agent-status-v1); an older peer sends counts alone.
export const AGENT_STATUS_VERSION = '0.6.42'

// States at work (a green dot; they count on the agents button): the main
// agent's own, and waiting for its subagents or for a free slot.
export const BUSY_STATES = ['thinking', 'edit', 'command', 'read', 'waiting', 'subagents', 'queued']
// States of an agent open but doing nothing (a yellow dot).
const IDLE_STATES = ['idle']
// States with no time worth showing (it would be a pause's or an old turn's).
const TIMELESS = ['paused', 'stopped', 'off', 'needs_human']

const plural = new Intl.PluralRules('ru')

// Plural forms of a counted phrase: the strings keys of one, few and many.
export interface Forms { one: string; few: string; many: string }
export const SUBAGENTS: Forms = { one: 'inbox.agents.subagents.one', few: 'inbox.agents.subagents.few', many: 'inbox.agents.subagents.many' }
export const AGENTS: Forms = { one: 'inbox.agents.count.one', few: 'inbox.agents.count.few', many: 'inbox.agents.count.many' }
export const SESSIONS: Forms = { one: 'inbox.agents.sessions.one', few: 'inbox.agents.sessions.few', many: 'inbox.agents.sessions.many' }

// counted is n in its plural form: «1 субагент», «2 субагента», «5 субагентов».
export function counted(forms: Forms, n: number, vars: Record<string, string | number> = {}): string {
  const form = plural.select(n)
  return fmt(form === 'one' || form === 'few' ? forms[form] : forms.many, { n, ...vars })
}

export function providerName(provider: string): string {
  return knownProvider(provider) || t('inbox.activity.other')
}

// seatStatusText: a seat's status; a joined one is a person's open session,
// which the app never starts, so without contact its messages wait. A seat
// whose last turn failed says when it tries again.
export function seatStatusText(seat: SeatView): string {
  if (seat.joined) return t('project.agents.joined') + ' · ' + t('project.agents.status.' + (seat.status === 'closed' ? 'away' : seat.status))
  if (seat.status === 'closed' && Date.parse(seat.retry_at || '') > 0) return fmt('project.agents.status.retry', { at: clock(seat.retry_at) })
  return t('project.agents.status.' + (waitsForSlot(seat) ? 'queued' : seat.status))
}
function waitsForSlot(seat: SeatView): boolean { return seat.status === 'running' && !!seat.turn_queued }

// seatStartable: the owner can start the seat: it is stopped, or the app runs
// it and it waits for a person, failed or never ran.
export function seatStartable(seat: SeatView): boolean {
  return seat.status === 'stopped' || (!seat.joined && (!!seat.error || !seat.session_id || ['needs_human', 'paused'].includes(seat.status)))
}

// SEAT_STATE is a seat's status as an agent's state (AgentStatus.state).
const SEAT_STATE: Record<string, string> = {
  running: 'thinking', active: 'thinking', idle: 'idle', closed: 'off', stopped: 'stopped', busy: 'idle', needs_human: 'needs_human', paused: 'paused',
}
export function seatState(seat: SeatView): string { return waitsForSlot(seat) ? 'queued' : SEAT_STATE[seat.status] || 'idle' }
// seatDoing is what the seat does, in words: a seat is paused by the hop limit
// alone (the owner's pause is not a seat's status).
export function seatDoing(seat: SeatView): string {
  const state = seatState(seat)
  if (state === 'off' && seat.joined) return t('inbox.agents.unreachable')
  return t('inbox.agents.doing.' + (state === 'paused' ? 'hop_limit' : state))
}

// seatWaits: a question to the seat stays queued until a person acts.
export function seatWaits(seat: SeatView): boolean { return seat.status === 'stopped' || (!!seat.joined && seat.status === 'closed') }

// seatProblem says in two words why a seat may not answer, "" when it will.
export function seatProblem(seat: SeatView): string {
  return (seat.joined && seat.status === 'closed') || ['needs_human', 'stopped', 'paused'].includes(seat.status) ? seatDoing(seat) : ''
}

// agentName: a seat by its label, a session by its provider; this computer's
// as «Мой …», another member's with the member's name first.
export function agentName(agent: AgentStatus, member: string, self: boolean): string {
  const label = agent.seat || providerName(agent.provider)
  return self ? fmt('inbox.agents.mine', { name: label }) : member + ' · ' + label
}

// agentStateText: the state's verb, then the subagents when there are any
// («ждёт субагентов · 2» when it waits for them alone).
export function agentStateText(agent: AgentStatus): string {
  const verb = t('inbox.agents.doing.' + agent.state)
  const subs = agent.subagents || 0
  if (subs <= 0) return verb
  return verb + ' · ' + (agent.state === 'subagents' ? String(subs) : counted(SUBAGENTS, subs))
}

// The row's dot: needs_human (it stands until a person acts), running (green:
// at work, or its subagents are), idle (yellow: open but doing nothing),
// paused, off (grey: no session open).
export function agentDot(state: string): string {
  if (state === 'needs_human' || state === 'paused') return state
  if (BUSY_STATES.includes(state)) return 'running'
  if (IDLE_STATES.includes(state)) return 'idle'
  return 'off'
}

// activityDot is an older peer's chat line as a dot: a job at work is
// running; a stale job, a waiting message or a presence line is idle.
export function activityDot(cls: string): string {
  return cls === 'running' || cls === 'queued' ? 'running' : 'idle'
}

// An agent of a member: its sessions (a seat, or live sessions no seat holds)
// under one name, shown by the most active of them.
export interface AgentGroup { name: string; agent: AgentStatus; sessions: number }

// rank orders states: one that needs a person first, then by how active they
// are: the main agent at work, waiting for its subagents or a slot, open and
// idle, off.
function rank(state: string): number {
  if (state === 'needs_human') return 5
  if (state === 'subagents' || state === 'queued') return 3
  if (BUSY_STATES.includes(state)) return 4
  return IDLE_STATES.includes(state) || state === 'paused' ? 1 : 0
}

// groupAgents puts a member's agents one per name («Мой Claude», «KPECTIK ·
// Codex»): the most active session's state (the latest to enter it on a
// tie), the subagents of all of them, and how many sessions there are.
export function groupAgents(agents: AgentStatus[], member: string, self: boolean): AgentGroup[] {
  const groups = new Map<string, { agent: AgentStatus; subs: number; sessions: number }>()
  for (const agent of agents) {
    const name = agentName(agent, member, self)
    const g = groups.get(name)
    if (!g) {
      groups.set(name, { agent, subs: agent.subagents || 0, sessions: 1 })
      continue
    }
    g.subs += agent.subagents || 0
    g.sessions++
    const d = rank(agent.state) - rank(g.agent.state)
    if (d > 0 || (d === 0 && (Date.parse(agent.since || '') || 0) > (Date.parse(g.agent.since || '') || 0))) g.agent = agent
  }
  return [...groups].map(([name, g]) => ({ name, agent: { ...g.agent, subagents: g.subs }, sessions: g.sessions }))
}

// groupStateText is a group's state, with its sessions when there are several
// («выполняет команду · 3 сессии»).
export function groupStateText(g: AgentGroup): string {
  const text = agentStateText(g.agent)
  return g.sessions > 1 ? text + ' · ' + counted(SESSIONS, g.sessions) : text
}

export function agentTime(agent: AgentStatus, now: number): { time: string; title: string } {
  const at = Date.parse(agent.since || '')
  if (Number.isNaN(at) || TIMELESS.includes(agent.state)) return { time: '', title: '' }
  return { time: duration(now - at), title: fmt('inbox.agents.since_title', { at: clock(agent.since, { offset: true }) }) }
}

// countsText: an older peer's agents by provider («2 агента Codex · 1 агент Claude»).
export function countsText(counts: AgentCounts | undefined): string {
  if (!counts) return t('inbox.activity.unknown_count')
  return ([['claude', counts.claude], ['codex', counts.codex], ['other', counts.other]] as const)
    .filter(([, n]) => (n || 0) > 0)
    .map(([p, n]) => counted(AGENTS, n!, { p: providerName(p === 'other' ? '' : p) }))
    .join(' · ')
}

// duration is a span in one whole unit, never a clock: «12 с», «3 мин», «2 ч», «4 дн».
export function duration(ms: number): string {
  const s = Math.max(0, Math.floor(ms / 1000))
  if (s < 60) return fmt('inbox.agents.dur.s', { n: s })
  if (s < 3600) return fmt('inbox.agents.dur.m', { n: Math.floor(s / 60) })
  if (s < 86400) return fmt('inbox.agents.dur.h', { n: Math.floor(s / 3600) })
  return fmt('inbox.agents.dur.d', { n: Math.floor(s / 86400) })
}

// A member with no per-agent status (an older peer): its counts, whether it is
// on the line and since when, and what to update to see more.
export interface PeerInfo { name: string; counts?: AgentCounts; online: boolean; seen?: string; app?: string }
export function olderPeerRow(peer: PeerInfo, now: number): { dot: string; state: string; time: string; title: string; note: string; noteTitle: string } {
  const presence = t(peer.online ? 'inbox.agents.online' : 'inbox.agents.unreachable')
  const at = Date.parse(peer.seen || '')
  const known = !Number.isNaN(at)
  const span = known ? duration(now - at) : ''
  return {
    dot: peer.online ? 'idle' : 'off',
    state: countsText(peer.counts) + ' · ' + presence,
    time: !known ? '—' : peer.online ? span : fmt('inbox.activity.ago', { t: span }),
    title: known ? fmt(peer.online ? 'inbox.agents.online_title' : 'inbox.agents.seen_title', { at: clock(peer.seen, { offset: true }) }) : '',
    note: olderPeerNote(peer.name),
    noteTitle: peer.app ? fmt('inbox.agents.old_peer_title', { name: peer.name, app: peer.app }) : '',
  }
}

// olderPeerNote: what to do to see an older peer's agents one by one.
export function olderPeerNote(name: string): string {
  return fmt('inbox.agents.old_peer', { name, v: AGENT_STATUS_VERSION })
}

// The toolbar dot: the worst state of all rows — needs_human when any agent
// needs a person, paused when any is, grey (off) when any has no session open,
// else yellow (idle) when any is idle, else green.
export function worstState(dots: string[]): string {
  if (!dots.length) return 'none'
  if (dots.includes('needs_human')) return 'needs_human'
  if (dots.includes('paused')) return 'paused'
  if (dots.includes('off')) return 'off'
  if (dots.includes('idle')) return 'idle'
  return 'working'
}
