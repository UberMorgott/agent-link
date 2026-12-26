<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import {
  authorName, authorTitle, clock, continues, genitiveName, isAgent, messageTick, modelText, others, preview, when, whoColor,
} from '@/lib/chat'
import { bodyText } from '@/lib/attachments'
import { fmt, t } from '@/lib/runtime'
import MessageAttachments from '@/components/MessageAttachments.vue'
import UButton from '@nuxt/ui/components/Button.vue'
import UChatMessage from '@nuxt/ui/components/ChatMessage.vue'
import UChatMessages from '@nuxt/ui/components/ChatMessages.vue'
import UIcon from '@nuxt/ui/components/Icon.vue'
import USkeleton from '@nuxt/ui/components/Skeleton.vue'
import { icon } from '@/lib/icons'
import { isShared } from '@/lib/localChats'
import { useAppStore } from '@/stores/app'
import { useInboxStore } from '@/stores/inbox'
import { useProjectsStore } from '@/stores/projects'
import type { ChatMessage, SeatDelivery } from '@/types'

const app = useAppStore()
const inbox = useInboxStore()
const projects = useProjectsStore()
const list = ref<HTMLElement | null>(null)

interface Bubble {
  m: ChatMessage
  event: boolean
  out: boolean
  cont: boolean
  cls: string
  who: string
  icon: string
  author: string
  model: string
  seats: SeatDelivery[]
  fyi: string
  quote: string
  note: string
  tick: { state: string; label: string } | null
  canReply: boolean
}

const local = computed(() => projects.byID(inbox.project)?.scope === 'local')
const readOnly = computed(() => local.value && !isShared(projects.byID(inbox.project)))

const bubbles = computed<Bubble[]>(() => {
  const self = app.self
  const info = inbox.chat
  const msgs = inbox.messages
  const byID = new Map(msgs.map((m) => [m.id, m]))
  return msgs.map((m, i) => {
    if (m.kind === 'chat_members') {
      const names = { names: (m.participants || []).join(', ') }
      return {
        m, event: true, out: false, cont: false, cls: 'msg-event', who: '', icon: '', model: '', seats: [], fyi: '', quote: '', note: '', tick: null, canReply: false,
        author: m.from === self ? fmt("inbox.event.members_self", names) : fmt("inbox.event.members", { ...names, name: authorName(m.from, self) }),
      }
    }
    if (m.kind === 'chat_open' || m.kind === 'chat_close') {
      // A project has one chat: closing it archives its history, and the chat
      // that takes over (prev) opens with the history in the archive.
      const inProject = inbox.project !== 'legacy' && !info?.legacy
      const [key, own] = m.kind === 'chat_close'
        ? (inProject ? ["inbox.event.archive", "inbox.event.archive_self"] : ["inbox.event.close", "inbox.event.close_self"])
        : (inProject && info?.prev ? ["inbox.event.reopen", "inbox.event.reopen_self"] : ["inbox.event.open", "inbox.event.open_self"])
      return {
        m, event: true, out: false, cont: false, cls: 'msg-event', who: '', icon: '', model: '', seats: [], fyi: '', quote: '', note: '', tick: null, canReply: false,
        author: m.from === self ? t(own) : fmt(key, { name: authorName(m.from, self) }),
      }
    }
    const agent = isAgent(m)
    const out = m.direction === 'out'
    // A local chat's agents show their model, so another one starts a new head.
    const model = local.value ? modelText(m) : ''
    const cont = continues(msgs[i - 1], m) && (!local.value || modelText(msgs[i - 1]) === model)
    const parent = m.reply_to ? byID.get(m.reply_to) : undefined
    // Whom a group message asks; in a chat of two it is always the other side.
    const asks = (m.responders || []).filter((name) => name !== m.from)
    const names = asks.length && others(info, self).length > 1 ? asks.map((n) => genitiveName(n, self)) : []
    // The local agents (seats) it asks, by their labels; the node reports how it
    // reached each (seat_delivery), else nothing is said of its delivery.
    const reached = (local.value && m.seat_delivery) || []
    const seats = projects.seats[inbox.project] || []
    for (const id of m.ask_seats || []) if (!reached.some((d) => d.seat === id)) names.push(m.from + ' · ' + (seats.find((s) => s.id === id)?.label || t("inbox.seats.agent")))
    const tick = messageTick(m, info)
    return {
      m, event: false, out, cont,
      cls: 'msg ' + (out ? 'out' : 'in') + (agent ? ' agent' : ' human') + (cont ? ' cont' : ''),
      // Every member has its own color, its agents' messages too; the icon
      // after the name tells a person from an agent.
      who: whoColor(m.from, projects.colorOf(inbox.project, m.from)),
      icon: agent ? 'agent' : 'human',
      author: authorTitle(m, projects.displayOf(inbox.project, m.from)),
      model, seats: reached,
      // A person's own message the local agent has not seen yet: it gets it as
      // information, not as a request.
      // An unread reply whose session ended waits for a person (needs_human).
      fyi: m.needs_human ? t("inbox.needs_human") : m.own_human && m.unread ? t("inbox.author.fyi") : '',
      quote: parent ? fmt("inbox.reply_to", { name: genitiveName(parent.from, self), text: preview(parent.body, 70) }) : '',
      note: names.length ? fmt("inbox.asks", { names: names.join(', ') }) : '',
      tick,
      // Own messages get no reply button: a reference to oneself asks nobody;
      // a local agent's message does (the reply asks that agent).
      // The agents' private local chat is read-only for a person.
      canReply: !!info && !info.legacy && !info.closed && !readOnly.value && (!out || !!m.agent?.seat),
    }
  })
})

function node(id: string): HTMLElement | null {
  return list.value?.querySelector<HTMLElement>('[data-message-id="' + CSS.escape(id) + '"]') ?? null
}

function reveal(id: string | undefined) {
  const target = id ? node(id) : null
  if (!target) return
  target.focus({ preventScroll: true })
  target.scrollIntoView({ block: 'center' })
}

// The view follows new messages only when it was already at the bottom;
// otherwise it stays where it was.
let snapshot = { nearBottom: true, top: 0, height: 0 }
let seenIntent = 0
const source = () => [inbox.messages, inbox.scrollIntent] as const
watch(source, () => {
  const el = list.value
  if (el) snapshot = { nearBottom: el.scrollHeight - el.clientHeight - el.scrollTop <= 80, top: el.scrollTop, height: el.scrollHeight }
}, { flush: 'pre' })
watch(source, () => {
  const el = list.value
  if (!el) return
  const intent = inbox.scrollIntent
  const kind = intent.n !== seenIntent ? intent.kind : 'auto'
  seenIntent = intent.n
  const anchor = inbox.selectedMessage
  if (anchor && node(anchor)) {
    reveal(anchor)
    inbox.selectedMessage = ''
  } else if (kind === 'prepended') el.scrollTop = snapshot.top + (el.scrollHeight - snapshot.height)
  else if (kind === 'reset' || snapshot.nearBottom) el.scrollTop = el.scrollHeight
  else el.scrollTop = snapshot.top
}, { flush: 'post' })
</script>

<template>
  <!-- #messages is the scroll box; ChatMessages finds it as its scroll parent
       and offers the jump to the newest message when scrolled up. -->
  <div class="relative flex min-h-0 flex-1 flex-col">
    <div
      id="messages"
      ref="list"
      class="conversation-timeline min-h-0 flex-1 overflow-y-auto py-4"
    >
      <div class="chat-column">
        <!-- Until the chat answers, its shape; a failed load says so above
             (ChatView #chat_error); only a loaded chat is called empty. -->
        <div
          v-if="!inbox.messages.length && !inbox.chat && !inbox.subtitleError && inbox.selectedChat"
          class="chat-loading flex flex-col gap-4 py-6"
          aria-busy="true"
        >
          <USkeleton class="h-14 w-3/5 rounded-2xl" />
          <USkeleton class="ms-auto h-10 w-2/5 rounded-2xl" />
          <USkeleton class="h-20 w-2/3 rounded-2xl" />
        </div>
        <p
          v-else-if="!inbox.messages.length && inbox.chat"
          class="empty py-10 text-center text-sm text-muted"
        >
          {{ t("inbox.empty_conversation") }}
        </p>
        <div
          v-else-if="inbox.hasOlder"
          class="msg-older flex justify-center pb-4"
        >
          <UButton
            :label="t('inbox.older')"
            color="neutral"
            variant="ghost"
            size="sm"
            @click="inbox.loadOlder"
          />
        </div>
        <UChatMessages
          v-if="inbox.messages.length"
          compact
          :should-scroll-to-bottom="false"
          :ui="{ root: 'px-0' }"
        >
          <template
            v-for="b in bubbles"
            :key="b.m.id"
          >
            <div
              v-if="b.event"
              :class="b.cls"
              :data-message-id="b.m.id"
              tabindex="-1"
            >
              <strong class="msg-author">{{ b.author }}</strong>
              <time
                class="msg-time"
                :datetime="b.m.created_at"
                :title="when(b.m.created_at, { offset: true })"
              >{{ clock(b.m.created_at) }}</time>
            </div>
            <UChatMessage
              v-else
              :id="b.m.id"
              :role="b.out ? 'user' : 'assistant'"
              :parts="[]"
              :side="b.out ? 'right' : 'left'"
              variant="naked"
              color="neutral"
              compact
              :class="b.cls"
              :ui="{ content: 'msg-bubble px-3.5 py-2 rounded-2xl', container: (b.out ? 'max-w-[92%] sm:max-w-[75%] ' : '') + (b.cont ? 'pb-1.5' : 'pb-3') }"
              :style="{ '--who': b.who }"
              :data-message-id="b.m.id"
              tabindex="-1"
            >
              <template
                v-if="!b.cont"
                #header
              >
                <div class="msg-head">
                  <strong class="msg-author">{{ b.author }}</strong>
                  <span
                    v-if="b.model"
                    class="msg-model"
                  >{{ b.model }}</span>
                  <UIcon
                    :name="icon(b.icon)"
                    class="msg-icon"
                    :aria-label="t(b.icon === 'agent' ? 'inbox.author.is_agent' : 'inbox.author.is_human')"
                    :title="t(b.icon === 'agent' ? 'inbox.author.is_agent' : 'inbox.author.is_human')"
                  />
                  <span
                    v-if="b.fyi"
                    class="msg-fyi"
                  >{{ b.fyi }}</span>
                </div>
              </template>
              <template #content>
                <button
                  v-if="b.quote"
                  type="button"
                  class="msg-quote"
                  @click="reveal(b.m.reply_to)"
                >
                  {{ b.quote }}
                </button>
                <pre
                  v-if="bodyText(b.m.body, b.m.attachments) || !b.m.attachments?.length"
                  class="msg-body"
                >{{ bodyText(b.m.body, b.m.attachments) }}</pre>
                <MessageAttachments
                  v-if="b.m.attachments?.length"
                  :project="inbox.project"
                  :items="b.m.attachments"
                />
                <div class="msg-foot">
                  <span
                    v-if="b.note"
                    class="msg-note"
                  >{{ b.note }}</span>
                  <time
                    class="msg-time"
                    :datetime="b.m.created_at"
                    :title="when(b.m.created_at, { offset: true })"
                  >{{ clock(b.m.created_at) }}</time>
                  <span
                    v-if="b.tick"
                    class="msg-ticks"
                    :class="b.tick.state"
                    role="img"
                    :title="b.tick.label"
                    :aria-label="b.tick.label.replace(/\n/g, '; ')"
                  >
                    <UIcon
                      :name="icon(b.tick.state)"
                      class="msg-tick-icon"
                    />
                  </span>
                  <button
                    v-if="b.canReply"
                    type="button"
                    class="msg-reply"
                    @click="inbox.setReply(b.m)"
                  >
                    {{ t("inbox.reply") }}
                  </button>
                </div>
                <ul
                  v-if="b.seats.length"
                  class="msg-seats"
                >
                  <li
                    v-for="d in b.seats"
                    :key="d.seat"
                    :class="d.state"
                    :data-seat-delivery="d.seat"
                  >
                    <UIcon
                      :name="icon(d.state === 'failed' ? 'held' : d.state)"
                      class="msg-tick-icon"
                    />
                    <span>{{ d.label }}: {{ t('inbox.seats.' + d.state) }}{{ d.reason ? ' — ' + d.reason : '' }}</span>
                  </li>
                </ul>
              </template>
            </UChatMessage>
          </template>
        </UChatMessages>
      </div>
    </div>
  </div>
</template>
