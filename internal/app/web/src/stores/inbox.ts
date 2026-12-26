// The open chat of a project and the toasts for news. A chat, its messages and
// the live activity of every participant come from /ui/api/projects/{pid}/…;
// the chat lists live in stores/projects.ts, and SSE "project:<pid>" events
// reload them (stores/app.ts), which reloads the open chat too.
import { defineStore } from 'pinia'
import { useToast, type Toast } from '@nuxt/ui/composables/useToast'
import { computed, ref, shallowRef, watch } from 'vue'
import { api, chatPath, projectPath } from '@/lib/api'
import { authorLabel, isNews, isUnread, legacyPeerOld, others, preview } from '@/lib/chat'
import { currentRoute, openChat, openProject } from '@/lib/nav'
import { confirmAction } from '@/lib/confirm'
import { isShared } from '@/lib/localChats'
import { fmt, t } from '@/lib/runtime'
import { isNarrow } from '@/layout/composables/layout'
import { useAppStore } from './app'
import { useAttachmentsStore } from './attachments'
import { useProjectsStore } from './projects'
import type { ChatInfo, ChatMessage, SentMessage } from '@/types'

export const PAGE_SIZE = 200
// MAX_PAGE: the most messages one request answers (projects_api.go chatMessages).
export const MAX_PAGE = 1000
// A toast (Nuxt UI's useToast) only announces news: it leaves on its own after
// MESSAGE_TOAST_TIMEOUT, and the close button drops it right away. Failures
// keep their own place — the connection banner stays until the problem is gone.
export const MESSAGE_TOAST_TIMEOUT = 6000
// MAX_TOASTS: the most messages one refresh announces.
const MAX_TOASTS = 3

interface MessageNews {
  notificationID: string
  project: string
  chat: string
  message: string
  from: string
  body: string
}


// Storage keys; built so no key reads as a dictionary key.
const READS_KEY = 'agentlink.reads.v2:'
const NOTIFICATIONS_KEY = 'agentlink.notifications.v1:'

function storageGet(key: string): string | null {
  try { return localStorage.getItem(key) } catch { return null }
}
function storageSet(key: string, value: string) {
  try { localStorage.setItem(key, value) } catch { /* storage may be unavailable */ }
}

// chatKey names one chat across projects: drafts and read cursors use it.
export function chatKey(project: string, chat: string) { return project + ':' + chat }

export const useInboxStore = defineStore('inbox', () => {
  const app = useAppStore()
  const projects = useProjectsStore()

  const project = ref('') // the project of the open chat
  const selectedChat = ref('')
  const selectedMessage = ref('')
  const chat = shallowRef<ChatInfo | null>(null)
  const messages = shallowRef<ChatMessage[]>([]) // the open chat, ascending by seq
  const hasOlder = ref(false)
  // How the timeline keeps its scroll after the next render.
  const scrollIntent = ref<{ kind: 'reset' | 'prepended' | 'auto'; n: number }>({ kind: 'auto', n: 0 })
  const drafts = ref<Record<string, string>>({}) // by chatKey
  const composer = ref('')
  const replyTo = shallowRef<ChatMessage | null>(null)
  const sendResult = ref('')
  const subtitleError = ref('')
  const sending = ref(false)
  const closing = ref(false)
  const focusComposer = ref(0)

  // starting: the project's one chat is being started (startChat).
  const starting = ref(false)
  const startResult = ref('')

  // Read cursors (D11): the last seq seen per chatKey; "<pid>:" marks a
  // project whose history has been seeded.
  const reads = ref<Record<string, number>>({})
  const toast = useToast()

  // Every answer carries the generation it was asked in: switching the
  // project or the chat drops what was still on its way.
  let generation = 0
  let readsNode = ''
  let notificationNode = ''
  let notificationIDs: string[] = []

  function chatVisible() { return currentRoute() === 'chat' }
  function intend(kind: 'reset' | 'prepended' | 'auto') { scrollIntent.value = { kind, n: scrollIntent.value.n + 1 } }
  function openKey() { return chatKey(project.value, selectedChat.value) }

  // --- read markers, kept per node ---

  function persistReads() {
    if (readsNode) storageSet(READS_KEY + readsNode, JSON.stringify(reads.value))
  }
  function loadReads() {
    const node = app.self
    if (!node || readsNode === node) return
    readsNode = node
    const saved = storageGet(READS_KEY + node)
    let value: unknown
    try { value = saved === null ? null : JSON.parse(saved) } catch { value = null }
    reads.value = value && typeof value === 'object' ? value as Record<string, number> : {}
  }
  // seedReads: the first time a project's chats are seen, its history so far
  // counts as read.
  function seedReads() {
    loadReads()
    if (!readsNode) return
    let next: Record<string, number> | null = null
    // A project gone from the list (a temporary local chat that ended, one
    // left) takes its cursors with it.
    if (projects.list) {
      const known = new Set(projects.list.map((p) => p.id))
      const kept = Object.fromEntries(Object.entries(reads.value).filter(([key]) => known.has(key.slice(0, key.indexOf(':')))))
      if (Object.keys(kept).length !== Object.keys(reads.value).length) next = kept
    }
    for (const [pid, list] of Object.entries(projects.chats)) {
      if (Object.hasOwn(next ?? reads.value, pid + ':')) continue
      next ??= { ...reads.value }
      next[pid + ':'] = 0
      for (const c of list) next[chatKey(pid, c.id)] = c.last_seq || 0
    }
    if (next) { reads.value = next; persistReads() }
  }
  function markRead(pid: string, info: ChatInfo) {
    const key = chatKey(pid, info.id)
    if ((reads.value[key] || 0) >= (info.last_seq || 0)) return
    reads.value = { ...reads.value, [key]: info.last_seq || 0 }
    persistReads()
  }
  // readOf is the read cursor of a chat.
  function readOf(pid: string, id: string): number { return reads.value[chatKey(pid, id)] || 0 }
  // unreadCount is how many of a project's chats have news for this member.
  function unreadCount(pid: string): number {
    const shared = isShared(projects.byID(pid))
    return (projects.chats[pid] || []).filter((c) => isUnread(c, openKey() === chatKey(pid, c.id), readOf(pid, c.id), shared)).length
  }

  // Legacy two-person chats still ask their only peer by default. Project
  // chat messages are ordinary messages to the group.
  function messageAsk(info: ChatInfo): string[] {
    if (project.value !== 'legacy') return []
    const names = others(info, app.self)
    return names.length === 1 ? names : []
  }

  // --- loading ---

  // loadChat reads a chat and its newest messages. A reset shows the last
  // PAGE_SIZE; a refresh re-reads the newest end of what is shown (with room
  // for what is new, up to the server's MAX_PAGE) and keeps the older part, so
  // pages loaded with «Показать раньше» stay and the newest never drop.
  async function loadChat(id: string, reset: boolean) {
    const ticket = ++generation
    const pid = project.value
    const shown = reset ? [] : messages.value
    const limit = Math.min(MAX_PAGE, shown.length + PAGE_SIZE)
    const [info, items] = await Promise.all([
      api<ChatInfo>('GET', chatPath(pid, id)),
      api<ChatMessage[]>('GET', chatPath(pid, id, 'messages?limit=' + limit)),
    ])
    if (ticket !== generation || project.value !== pid || selectedChat.value !== id) return
    const tail = Array.isArray(items) ? [...items].sort((a, b) => a.seq - b.seq) : []
    const from = tail[0]?.seq ?? 0
    const last = shown[shown.length - 1]?.seq || 0
    // A full answer that starts past the newest shown message left a gap:
    // show it from scratch, the rest being older.
    const gap = tail.length === limit && from > last + 1
    if (reset || gap || !shown.length) {
      hasOlder.value = tail.length === limit
      messages.value = tail
    } else {
      const first = shown[0]!.seq
      messages.value = shown.filter((m) => m.seq < from).concat(tail.filter((m) => m.seq >= first))
    }
    chat.value = info
    markRead(pid, info)
    intend(reset || gap ? 'reset' : 'auto')
  }

  async function loadOlder() {
    const id = selectedChat.value
    const pid = project.value
    const first = messages.value[0]?.seq || 0
    if (!id || !first) return
    const ticket = generation
    try {
      const items = await api<ChatMessage[]>('GET', chatPath(pid, id, 'messages?before=' + first + '&limit=' + PAGE_SIZE))
      if (ticket !== generation || selectedChat.value !== id || !Array.isArray(items)) return
      hasOlder.value = items.length === PAGE_SIZE
      const known = new Set(messages.value.map((m) => m.id))
      messages.value = items.filter((m) => !known.has(m.id)).concat(messages.value).sort((a, b) => a.seq - b.seq)
      intend('prepended')
    } catch (error) { sendResult.value = (error as Error).message }
  }

  function saveDraft(key: string) {
    if (key && !key.endsWith(':')) drafts.value = { ...drafts.value, [key]: composer.value }
  }

  // --- whom a message in a shared local chat asks: its seats, by id ---

  const picks = ref<string[]>([]) // kept while the chat is open
  const replyPicks = ref<string[]>([]) // for the reply being written
  const askable = computed(() => (isShared(projects.byID(project.value)) ? projects.seats[project.value] || [] : []))
  // replySeat: the seat whose message is answered; the node always asks it
  // (SendRequest), so it cannot be left out. That holds before the seats are
  // known too; a seat no longer among them is asked nothing.
  const replySeat = computed(() => {
    const seat = isShared(projects.byID(project.value)) && replyTo.value?.agent?.seat || ''
    const known = projects.seats[project.value]
    return !known || known.some((s) => s.id === seat) ? seat : ''
  })
  const askSeats = computed(() => {
    const chosen = replyTo.value ? replyPicks.value : picks.value
    return askable.value.map((s) => s.id).filter((id) => id === replySeat.value || chosen.includes(id))
  })
  function setAskSeats(ids: string[]) { (replyTo.value ? replyPicks : picks).value = ids }
  function toggleAskSeat(id: string) {
    setAskSeats(askSeats.value.includes(id) ? askSeats.value.filter((s) => s !== id) : [...askSeats.value, id])
  }

  // A reply to an agent starts with that agent alone, any other with the
  // chat's choice, which is back once the reply is sent or cancelled.
  function setReply(m: ChatMessage | null) {
    replyTo.value = m
    replyPicks.value = replySeat.value ? [] : [...picks.value]
    if (m) focusComposer.value++
  }

  // selectChat opens chat id of project pid ("" = none).
  async function selectChat(pid: string, id: string, messageID = '') {
    const previous = openKey()
    const next = chatKey(pid, id)
    if (previous !== next) {
      generation++
      saveDraft(previous)
      messages.value = []
      hasOlder.value = false
      chat.value = null
      composer.value = drafts.value[next] || ''
      picks.value = []
      setReply(null)
      sendResult.value = ''
      subtitleError.value = ''
    }
    if (project.value !== pid) startResult.value = ''
    project.value = pid
    selectedChat.value = id || ''
    selectedMessage.value = messageID || ''
    if (!id) return
    try { await loadChat(id, previous !== next || !messages.value.length) }
    catch (error) {
      if (project.value !== pid || selectedChat.value !== id) return
      sendResult.value = (error as Error).message
      subtitleError.value = (error as Error).message
    }
  }

  // --- the composer ---

  // canSend: there is something to send (text or a ready file) and nothing
  // on its way; the send button is disabled otherwise.
  function canSend(): boolean {
    const files = useAttachmentsStore()
    return !sending.value && !files.uploading && (composer.value.trim() !== '' || files.ready.length > 0)
  }

  async function submitMessage() {
    const info = chat.value
    // An empty message is never sent, and says nothing: the button is off.
    if (sending.value || !info || !canSend()) return
    const pid = project.value
    const id = info.id
    const key = chatKey(pid, id)
    // What goes out; whatever is typed or added while it is on its way stays.
    const files = useAttachmentsStore()
    const sentBody = composer.value
    const sentReply = replyTo.value
    const sentFiles = files.items.filter((p) => p.attachment).map((p) => p.key)
    sending.value = true
    sendResult.value = ''
    try {
      const body: Record<string, unknown> = { chat_id: id, body: sentBody, ask: messageAsk(info) }
      if (askSeats.value.length) body.ask_seats = askSeats.value
      if (sentReply) body.reply_to = sentReply.id
      if (files.ready.length) body.attachments = files.ready
      const sent = await api<SentMessage>('POST', projectPath(pid, 'send'), body)
      const here = openKey() === key
      if (here) {
        if (composer.value === sentBody) composer.value = ''
        if (replyTo.value === sentReply) setReply(null)
        files.removeKeys(sentFiles)
      }
      const draft = here ? composer.value : drafts.value[key] || ''
      drafts.value = { ...drafts.value, [key]: draft === sentBody ? '' : draft }
      // A legacy chat continues elsewhere: in a real chat, or in the plain
      // message's own legacy chat.
      const next = info.legacy ? sent.chat_id || 'legacy-' + sent.id + '-' + info.peer : sent.chat_id || id
      if (next !== id) {
        void projects.refreshChats(pid)
        if (here) openChat(pid, next)
        return
      }
      if (here) {
        await loadChat(id, false)
        // The person's own message is shown even when they were reading history.
        if (openKey() === key) intend('reset')
      }
    } catch (error) { sendResult.value = (error as Error).message }
    finally { sending.value = false }
  }
  // --- a project's one chat ---

  // activeChat is a project's one active chat, if it has one.
  function activeChat(pid: string): ChatInfo | null {
    return (projects.chats[pid] || []).find((c) => !c.legacy && !c.closed && !c.archived) || null
  }

  // openActive opens a project's one chat; without one (a new project) the
  // project's page offers to start it.
  function openActive(pid: string) {
    const found = activeChat(pid)
    if (found) openChat(pid, found.id)
    else openProject(pid)
  }

  // startChat starts the project's one chat with every member (the node
  // returns the chat the project already has, if any) and opens it.
  async function startChat(pid: string) {
    if (starting.value) return
    starting.value = true
    startResult.value = ''
    try {
      const view = projects.byID(pid)
      const everyone = (view?.members || []).filter((m) => !m.self).map((m) => m.name)
      const info = await projects.createChat(pid, everyone)
      openChat(pid, info.id)
      focusComposer.value++
    } catch (error) { startResult.value = (error as Error).message }
    finally { starting.value = false }
  }

  // openPeer opens the newest open chat of exactly this node and peer (the
  // network from before projects), or starts it.
  async function openPeer(pid: string, peer: string) {
    const want = [app.self, peer].sort().join('\n')
    const found = (projects.chats[pid] || []).find((c) => !c.legacy && !c.closed && [...(c.participants || [])].sort().join('\n') === want)
    if (found) { openChat(pid, found.id); return }
    try {
      const info = await projects.createChat(pid, [peer])
      openChat(pid, info.id)
    } catch (error) { startResult.value = (error as Error).message }
  }
  // --- members of a project chat: its owner invites and removes them ---

  const membersBusy = ref(false)

  // setMembers changes who is in chat id of project pid; it throws on failure.
  async function setMembers(pid: string, id: string, add: string[], remove: string[] = []) {
    if (membersBusy.value) return
    membersBusy.value = true
    try {
      const info = await api<ChatInfo>('POST', chatPath(pid, id, 'members'), { add, remove })
      if (openKey() === chatKey(pid, id)) chat.value = info
      projects.putChat(pid, info)
      void projects.refreshChats(pid)
    } finally { membersBusy.value = false }
  }

  async function confirmRemove(pid: string, id: string, name: string) {
    if (!(await confirmAction(fmt("inbox.members.remove_confirm", { name }), t("inbox.members.remove")))) return
    return setMembers(pid, id, [], [name])
  }

  // --- closing: the chat leaves the list at once and the view moves on ---

  async function closeChat() {
    const info = chat.value
    const pid = project.value
    if (!info || closing.value) return
    closing.value = true
    try {
      await api('POST', chatPath(pid, info.id, 'close'))
      const rest = (projects.chats[pid] || []).filter((c) => c.id !== info.id)
      const next = isNarrow.value ? null : rest.find((c) => !c.legacy) || rest[0]
      // Leave the chat before the list changes, so nothing reloads it.
      await selectChat(pid, '', '')
      projects.removeChat(pid, info.id)
      if (next) openChat(pid, next.id)
      else openProject(pid)
      void projects.refreshChats(pid)
    } catch (error) {
      sendResult.value = (error as Error).message
      subtitleError.value = (error as Error).message
    } finally { closing.value = false }
  }

  async function confirmClose() {
    const info = chat.value
    const key = !info?.legacy ? "inbox.close.confirm" : legacyPeerOld(info) ? "inbox.close.confirm_old" : "inbox.close.confirm_legacy"
    if (!(await confirmAction(t(key), t(info?.legacy ? "inbox.close.legacy" : "inbox.close")))) return
    return closeChat()
  }

  // --- «Очистить чат»: for every member the messages go to the project's
  // history (a dated snapshot) and the chat goes on empty with the same
  // members; the view moves to it ---

  // clearChat clears project pid's chat; the view moves to the emptied chat
  // when the old one was on screen. It throws on failure.
  async function clearChat(pid: string) {
    const info = activeChat(pid)
    if (!info || closing.value) return
    closing.value = true
    try {
      const fresh = await api<ChatInfo>('POST', chatPath(pid, info.id, 'archive'))
      const here = openKey() === chatKey(pid, info.id)
      projects.replaceChat(pid, info.id, fresh)
      if (here) {
        openChat(pid, fresh.id)
        focusComposer.value++
      }
      void projects.refreshChats(pid)
    } finally { closing.value = false }
  }

  async function confirmClear(pid: string) {
    if (!(await confirmAction(t("inbox.clear.confirm"), t("inbox.clear")))) return
    return clearChat(pid)
  }

  // --- notifications: a toast for a new incoming message in any chat ---

  function persistNotificationIDs(node: string, ids: string[]) {
    const bounded = [...new Set(ids)].slice(0, 500)
    storageSet(NOTIFICATIONS_KEY + node, JSON.stringify(bounded))
    notificationIDs = bounded
  }

  // showMessageToast: the toast and its «Открыть» both open the message.
  function showMessageToast(item: MessageNews) {
    const id = 'message:' + item.notificationID
    const open = () => {
      toast.remove(id)
      openChat(item.project, item.chat, item.message)
    }
    toast.add({
      id,
      title: item.from,
      description: item.body,
      duration: MESSAGE_TOAST_TIMEOUT,
      // The close button's props; the label falls through to its <button>.
      close: { 'aria-label': t("inbox.toast.close") } as Toast['close'],
      actions: [{ label: t("inbox.toast.open"), onClick: open }],
      onClick: open,
    })
  }

  // processIncomingChats announces the chats' news (isNews), by project.
  function processIncomingChats(byProject: Record<string, ChatInfo[]>) {
    const node = app.self
    // Nothing is announced before the first chats have arrived: they seed.
    if (!node || !Object.keys(byProject).length) return
    const items = Object.entries(byProject).flatMap(([pid, list]) => (list || [])
      .filter((c) => isNews(c, isShared(projects.byID(pid))))
      .map((c) => ({
        notificationID: c.last_message!.id, project: pid, chat: c.id, message: c.last_message!.id,
        from: authorLabel(c.last_message!, node), body: preview(c.last_message!.body, 120),
      })))
    if (notificationNode !== node) {
      notificationNode = node
      const saved = storageGet(NOTIFICATIONS_KEY + node)
      if (saved === null) { persistNotificationIDs(node, items.map((item) => item.notificationID)); return }
      let parsed: unknown
      try { parsed = JSON.parse(saved) } catch { parsed = [] }
      notificationIDs = Array.isArray(parsed) ? parsed as string[] : []
    }
    const known = new Set(notificationIDs)
    const open = chatVisible() ? openKey() : ''
    const unseen = items.filter((item) => !known.has(item.notificationID) && chatKey(item.project, item.chat) !== open)
    persistNotificationIDs(node, items.map((item) => item.notificationID).concat(notificationIDs))
    for (const item of unseen.slice(0, MAX_TOASTS)) showMessageToast(item)
  }

  // --- wiring ---

  let seenLists: Record<string, ChatInfo[]> = {}
  function onChats() {
    const lists = projects.chats
    seedReads()
    if (projects.loaded) processIncomingChats(lists)
    // The open chat reloads when its own project's list changed.
    const pid = project.value
    const id = selectedChat.value
    const changed = lists[pid] !== seenLists[pid]
    seenLists = lists
    if (id && changed && chatVisible()) loadChat(id, !messages.value.length).catch((error: Error) => { sendResult.value = error.message })
  }

  watch(() => projects.chats, onChats)
  watch(() => app.status, () => {
    seedReads()
    if (projects.loaded) processIncomingChats(projects.chats)
  })

  return {
    project, selectedChat, selectedMessage, chat, messages, hasOlder, scrollIntent, drafts, composer, replyTo, sendResult,
    subtitleError, sending, closing, focusComposer, reads, starting, startResult,
    askable, askSeats, replySeat, setAskSeats, toggleAskSeat, loadChat, loadOlder, saveDraft, setReply, selectChat, canSend, submitMessage,
    startChat, openPeer, activeChat, openActive, closeChat, confirmClose, clearChat, confirmClear, membersBusy, setMembers, confirmRemove, processIncomingChats, readOf, unreadCount, openKey,
  }
})
