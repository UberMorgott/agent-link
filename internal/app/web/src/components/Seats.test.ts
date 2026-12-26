import { describe, expect, it } from 'vitest'
import { authorLabel, continues } from '@/lib/chat'
import { SITE, fixture } from '@/test/backend'
import { answerConfirm, fakeBackend, mountApp, settle, unmountAll } from '@/test/harness'
import { useAppStore } from '@/stores/app'
import { useInboxStore } from '@/stores/inbox'
import { useProjectsStore } from '@/stores/projects'
import type { ChatInfo, ChatMessage, ProjectView, SeatView } from '@/types'

const $ = <T extends Element = HTMLElement>(sel: string) => document.querySelector<T>(sel)
const $$ = <T extends Element = HTMLElement>(sel: string) => Array.from(document.querySelectorAll<T>(sel))

const LOCAL_CHAT = 'local-chat-1'
const AT = '2026-09-01T10:00:00Z'
const SEATS: SeatView[] = [
  { id: 'seat-a', provider: 'claude', label: 'Claude Code', status: 'idle', session_id: 'c', joined: true },
  { id: 'seat-b', provider: 'codex', label: 'Codex', status: 'closed', session_id: 'x' },
  { id: 'seat-g', provider: 'agy', label: 'Gemini', status: 'closed', session_id: 'g', joined: true },
]
const said = (id: string, seq: number, seat: string, label: string, more: Partial<ChatMessage> = {}): ChatMessage => ({
  id, seq, from: 'alice', direction: 'out', body: id, created_at: AT, chat_id: LOCAL_CHAT, author_kind: 'agent', agent: { seat, label }, ...more,
})

// openLocal opens a local chat with three agents; view changes its project.
async function openLocal(view: Partial<ProjectView> = {}, info: Partial<ChatInfo> = {}, messages: ChatMessage[] = []) {
  const [chat] = fixture<ChatInfo[]>('chats')
  const api = fakeBackend()
  api.backend.projects.push({ ...fixture<ProjectView>('project_local'), id: 'LOCAL', ...view })
  api.backend.chats.LOCAL = [{ ...chat!, id: LOCAL_CHAT, project: 'LOCAL', participants: ['alice'], members: chat!.members?.filter((m) => m.self), ...info }]
  api.backend.messages[LOCAL_CHAT] = messages
  api.backend.seats.LOCAL = structuredClone(SEATS)
  await mountApp('/p/LOCAL/c/' + LOCAL_CHAT)
  useAppStore().status = { configured: true, node: 'alice' }
  await useProjectsStore().refreshAll()
  await settle()
  return api
}
const pick = (id: string) => $<HTMLButtonElement>('[data-ask-seat="' + id + '"]')!
const picked = () => $$('[data-ask-seat][aria-pressed="true"]').map((b) => b.dataset.askSeat)
async function say(text: string) {
  const inbox = useInboxStore()
  inbox.composer = text
  await inbox.submitMessage()
  await settle()
}

describe('a shared local chat', () => {
  it('asks one, several or all agents, keeps the choice, and says when a message only informs', async () => {
    const api = await openLocal()
    expect($('#send')).not.toBeNull()
    expect($('#chat_readonly')).toBeNull()
    expect(picked()).toEqual([])
    expect($('#seat_note')!.textContent).toBe('inbox.seats.inform')
    await say('к сведению')
    expect(api.backend.sent.at(-1)).not.toHaveProperty('ask_seats')

    pick('seat-a').click()
    await settle()
    expect($('#seat_note')!.textContent).toBe('')
    await say('одному')
    expect(api.backend.sent.at(-1)).toMatchObject({ chat_id: LOCAL_CHAT, ask_seats: ['seat-a'] })
    expect(picked()).toEqual(['seat-a'])

    pick('seat-g').click()
    await settle()
    await say('двоим')
    expect(api.backend.sent.at(-1)).toMatchObject({ ask_seats: ['seat-a', 'seat-g'] })

    $<HTMLButtonElement>('#ask_all')!.click()
    await settle()
    await say('всем')
    expect(api.backend.sent.at(-1)).toMatchObject({ ask_seats: ['seat-a', 'seat-b', 'seat-g'] })
    $<HTMLButtonElement>('#ask_all')!.click()
    await settle()
    expect(picked()).toEqual([])
  })

  it('preselects the agent a reply answers and returns to the choice after it', async () => {
    const api = await openLocal({}, {}, [said('m1', 1, 'seat-b', 'Codex')])
    pick('seat-a').click()
    await settle()
    $<HTMLButtonElement>('.msg-reply')!.click()
    await settle()
    expect(picked()).toEqual(['seat-b'])
    // The node asks the author of the answered message whatever is sent.
    expect(pick('seat-b').disabled).toBe(true)
    expect($('#seat_note')!.textContent).toBe('inbox.seats.author')
    pick('seat-g').click()
    await settle()
    await say('ответ')
    expect(api.backend.sent.at(-1)).toMatchObject({ reply_to: 'm1', ask_seats: ['seat-b', 'seat-g'] })
    expect(picked()).toEqual(['seat-a'])
    $<HTMLButtonElement>('.msg-reply')!.click()
    await settle()
    $<HTMLButtonElement>('#cancel_reply')!.click()
    await settle()
    expect(picked()).toEqual(['seat-a'])
  })

  it('shows the model and effort an agent reported, and nothing when it did not', async () => {
    await openLocal({}, {}, [
      said('m1', 1, 'seat-b', 'Codex', { agent: { seat: 'seat-b', label: 'Codex', model: 'gpt-x', effort: 'high' } }),
      said('m2', 2, 'seat-b', 'Codex', { agent: { seat: 'seat-b', label: 'Codex', model: 'gpt-y' } }),
      said('m3', 3, 'seat-g', 'Gemini'),
    ])
    const model = (id: string) => $('[data-message-id="' + id + '"] .msg-model')?.textContent
    expect([model('m1'), model('m2'), model('m3')]).toEqual(['gpt-x · high', 'gpt-y', undefined])
  })

  it('shows how a message reached each agent, and claims nothing without the report', async () => {
    const ask = { author_kind: 'human', agent: undefined, ask_seats: ['seat-a', 'seat-b', 'seat-g'] }
    await openLocal({}, {}, [
      said('m1', 1, '', '', {
        ...ask, seat_delivery: [
          { seat: 'seat-a', label: 'Claude Code', state: 'delivered' },
          { seat: 'seat-b', label: 'Codex', state: 'queued' },
          { seat: 'seat-g', label: 'Gemini', state: 'failed', reason: 'сессия закрыта' },
        ],
      }),
      said('m2', 2, '', '', ask),
    ])
    expect($$('[data-message-id="m1"] .msg-seats li').map((li) => li.textContent!.trim())).toEqual([
      'Claude Code: inbox.seats.delivered', 'Codex: inbox.seats.queued', 'Gemini: inbox.seats.failed — сессия закрыта',
    ])
    expect($('[data-message-id="m1"] .msg-note')).toBeNull()
    const plain = $('[data-message-id="m2"]')!
    expect(plain.querySelector('.msg-seats')).toBeNull()
    expect(plain.querySelector('.msg-ticks')).toBeNull()
    expect(plain.querySelector('.msg-note')).not.toBeNull()
  })

  it('marks a joined agent as an open session the app does not start', async () => {
    await openLocal()
    expect(pick('seat-g').title).toBe('project.agents.joined · project.agents.status.away')
    expect(pick('seat-b').title).toBe('project.agents.status.closed')
    $<HTMLButtonElement>('#chat_seats')!.click()
    await settle()
    expect($('[data-seat="seat-a"]')!.textContent).toContain('project.agents.joined · project.agents.status.idle')
    expect($('#seat_start_seat-g')).toBeNull()
  })

  it('opens a shared topic for writing, but not its archive snapshot', async () => {
    const topic = { ...fixture<ProjectView>('project_local_chat').local_chat!, scope: 'project' as const, topic: 'Дизайн', owner: undefined }
    await openLocal({ local_chat: topic }, { closed: true, archived: true }, [said('m1', 1, 'seat-b', 'Codex')])
    expect($('#send')).toBeNull()
    expect($('.msg-reply')).toBeNull()
    expect($('#chat_note')).not.toBeNull()
    await useInboxStore().selectChat('', '')
    unmountAll()
    await openLocal({ local_chat: topic }, {}, [said('m1', 1, 'seat-b', 'Codex')])
    expect($('#seat_row')).not.toBeNull()
    expect($('.msg-reply')).not.toBeNull()
  })
})

describe('local agents (seats)', () => {
  it('adds Claude, Codex and Gemini in the agents dialog, stops, starts and removes one', async () => {
    const LOCAL = 'LOCAL_SEATS'
    const api = fakeBackend()
    const site = api.backend.projects.find((p) => p.id === SITE)!
    api.backend.projects.push({ ...site, id: LOCAL, scope: 'local', has_invite: false, members: site.members.filter((m) => m.self) })
    await mountApp('/p/' + LOCAL)
    useAppStore().status = { configured: true, node: 'alice' }
    await useProjectsStore().refreshAll()
    await settle()
    const { calls, backend } = api
    const projects = useProjectsStore()
    projects.openDialog('agents', LOCAL)
    await settle()
    expect(calls).toContain('GET projects/' + LOCAL + '/seats')
    expect(document.body.textContent).toContain('project.agents.empty')
    expect(document.body.textContent).toContain('project.agents.hint')
    $<HTMLButtonElement>('#seat_add_claude')!.click()
    await settle()
    $<HTMLButtonElement>('#seat_add_codex')!.click()
    await settle()
    $<HTMLButtonElement>('#seat_add_agy')!.click()
    await settle()
    const seats = backend.seats[LOCAL]!
    expect(seats.map((s) => [s.provider, s.label])).toEqual([['claude', 'Claude'], ['codex', 'Codex'], ['agy', 'Gemini']])
    expect($$('#project_seats [data-seat]')).toHaveLength(3)
    const codex = seats[1]!.id
    $<HTMLButtonElement>('#seat_stop_' + codex)!.click()
    await settle()
    expect(backend.seats[LOCAL]![1]!.status).toBe('stopped')
    expect($('#seat_start_' + codex)).not.toBeNull()
    $<HTMLButtonElement>('#seat_start_' + codex)!.click()
    await settle()
    expect(backend.seats[LOCAL]![1]!.status).toBe('closed')
    $<HTMLButtonElement>('#seat_remove_' + codex)!.click()
    expect(await answerConfirm(false)).toContain('project.agents.remove_confirm')
    expect(calls).not.toContain('POST projects/' + LOCAL + '/seats/' + codex + '/remove')
    $<HTMLButtonElement>('#seat_remove_' + codex)!.click()
    await answerConfirm(true)
    expect(backend.seats[LOCAL]!.map((s) => s.label)).toEqual(['Claude', 'Gemini'])
    expect($$('#project_seats [data-seat]')).toHaveLength(2)
  })

  it('explains a network project has no add buttons and keeps stop/remove for an old seat', async () => {
    const api = fakeBackend()
    api.backend.seats[SITE] = [
      { id: 'old-a', provider: 'claude', label: 'Claude', status: 'idle', session_id: 'c-1' },
      { id: 'old-b', provider: 'codex', label: 'Codex', status: 'stopped', session_id: 'x-1' },
    ]
    await mountApp('/p/' + SITE)
    useAppStore().status = { configured: true, node: 'alice' }
    await useProjectsStore().refreshAll()
    await settle()
    useProjectsStore().openDialog('agents', SITE)
    await settle()
    expect(document.body.textContent).toContain('project.agents.network_hint')
    expect($('#seat_add_claude')).toBeNull()
    expect($('#seat_add_codex')).toBeNull()
    expect($('#seat_start_old-b')).toBeNull()
    expect($('#seat_stop_old-b')).toBeNull()
    expect($('#seat_stop_old-a')).not.toBeNull()
    expect($('#seat_remove_old-b')).not.toBeNull()
    // The API itself names why a network project takes no new seat.
    await expect(useProjectsStore().seatAction(SITE, 'add', 'claude')).rejects.toMatchObject({ code: 'seats_local_only' })
  })

  it('keeps local seats out of the shared project composer', async () => {
    const [chat] = fixture<ChatInfo[]>('chats')
    const api = fakeBackend()
    api.backend.seats[SITE] = [
      { id: 'seat-a', provider: 'claude', label: 'Claude', status: 'idle', session_id: 'c-1' },
      { id: 'seat-b', provider: 'codex', label: 'Codex', status: 'closed', session_id: 'x-1' },
    ]
    await mountApp('/p/' + SITE + '/c/' + chat!.id)
    useAppStore().status = { configured: true, node: 'alice' }
    await useProjectsStore().refreshAll()
    await settle()
    expect($('#seat_row')).toBeNull()
    const inbox = useInboxStore()
    inbox.composer = 'посмотри тесты'
    await inbox.submitMessage()
    await settle()
    expect(api.backend.sent.at(-1)).toEqual(expect.objectContaining({ chat_id: chat!.id, body: 'посмотри тесты', ask: [] }))
    expect(api.backend.sent.at(-1)).not.toHaveProperty('ask_seats')
  })

  it('shows a private local chat read-only: no composer, seat picker or reply', async () => {
    const [chat] = fixture<ChatInfo[]>('chats')
    const api = fakeBackend()
    const local = 'LOCAL_CHAT'
    const localChat = 'local-chat-1'
    const site = api.backend.projects.find((p) => p.id === SITE)!
    api.backend.projects.push({ ...site, id: local, scope: 'local', local_chat: fixture<ProjectView>('project_local_chat').local_chat, name: 'Local Claude ↔ Codex', display: 'Local Claude ↔ Codex', members: site.members.filter((m) => m.self) })
    api.backend.chats[local] = [{ ...chat!, id: localChat, project: local, participants: ['alice'], members: chat!.members?.filter((m) => m.self) }]
    api.backend.messages[localChat] = fixture<ChatMessage[]>('chat_messages').map((m) => ({ ...m, chat_id: localChat }))
    api.backend.seats[local] = [
      { id: 'seat-a', provider: 'claude', label: 'Claude', status: 'idle' },
      { id: 'seat-b', provider: 'codex', label: 'Codex', status: 'closed' },
    ]
    await mountApp('/p/' + local + '/c/' + localChat)
    useAppStore().status = { configured: true, node: 'alice' }
    await useProjectsStore().refreshAll()
    await settle()
    expect($('#ask_row')).toBeNull()
    expect($('#seat_row')).toBeNull()
    expect($('#send')).toBeNull()
    expect($('#chat_agent_pause')).toBeNull()
    expect(document.querySelectorAll('[data-message-id]').length).toBeGreaterThan(0)
    expect($('.msg-reply')).toBeNull()
    expect($('#chat_readonly')!.textContent).toContain('local_chat.readonly')
  })

  it('names a local agent as "<node> · <label>" and keeps agents apart', () => {
    const at = '2026-09-01T10:00:00Z'
    const codex: ChatMessage = { id: '1', seq: 1, from: 'alice', created_at: at, author_kind: 'agent', agent: { seat: 's2', label: 'Codex', provider: 'codex' } }
    const claude: ChatMessage = { id: '2', seq: 2, from: 'alice', created_at: at, author_kind: 'agent', agent: { seat: 's1', provider: 'claude' } }
    expect(authorLabel(codex, 'alice')).toBe('alice · Codex')
    expect(authorLabel(claude, 'alice')).toBe('alice · Claude')
    expect(authorLabel({ ...codex, agent: undefined }, 'alice')).toBe('inbox.author.own_agent')
    expect(continues(codex, claude)).toBe(false)
    expect(continues(codex, { ...codex, id: '3', seq: 3 })).toBe(true)
  })
})
