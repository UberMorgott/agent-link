<script setup lang="ts">
import { computed, reactive, ref } from 'vue'
import UButton from '@nuxt/ui/components/Button.vue'
import UCollapsible from '@nuxt/ui/components/Collapsible.vue'
import UIcon from '@nuxt/ui/components/Icon.vue'
import UInput from '@nuxt/ui/components/Input.vue'
import USwitch from '@nuxt/ui/components/Switch.vue'
import { api } from '@/lib/api'
import { icon } from '@/lib/icons'
import { fmt, t } from '@/lib/runtime'
import { useAppStore } from '@/stores/app'
import { useProjectsStore } from '@/stores/projects'
import type { AutonomyMode, AutonomyRequest, ProjectView, Status } from '@/types'

// «Автономия агентов»: the emergency stop of every project's agents and, per
// project, how far its agents work by themselves (mode, hop limit).
// Every change saves itself through its own request, not the settings form.
const props = defineProps<{ project?: string }>()
const app = useAppStore()
const projects = useProjectsStore()

const MODES: AutonomyMode[] = ['off', 'asked', 'full']

// A project's menu shows its own project; the settings page shows the local
// folders' chats of «Мои нейросети» (they have no menu, so set here), and a
// temporary or topic chat only while stopped, to resume it: else it
// follows its folder's.
const list = computed(() => (projects.list || []).filter((p) => !p.legacy && p.autonomy &&
  (props.project ? p.id === props.project
    : p.scope === 'local' && (!p.local_chat || !!p.autonomy.stopped))))

// The pause of a local chat's agents: a private chat has no composer, so it is here.
async function setStopped(p: ProjectView, on: boolean) {
  busy[p.id] = true
  notes[p.id] = ''
  try {
    await projects.stopAutonomy(p.id, on)
  } catch (e) {
    notes[p.id] = (e as Error).message
  } finally {
    busy[p.id] = false
  }
}
const stopAll = computed(() => !!app.status?.stop_all)
const stopBusy = ref(false)
const stopText = ref('')
// Per project: the text under its card (saved, an error) and a request running.
const notes = reactive<Record<string, string>>({})
const busy = reactive<Record<string, boolean>>({})
// The projects whose settings are open; a project's own menu shows its at once.
const opened = reactive<Record<string, boolean>>({})

async function setStop(on: boolean) {
  stopBusy.value = true
  stopText.value = ''
  try {
    app.status = await api<Status>('POST', 'autonomy/stop', { on })
  } catch (e) {
    stopText.value = (e as Error).message
  } finally {
    stopBusy.value = false
  }
}

async function save(p: ProjectView, body: AutonomyRequest) {
  busy[p.id] = true
  notes[p.id] = ''
  try {
    await projects.bind(p.id, body)
    notes[p.id] = t("autonomy.saved")
  } catch (e) {
    notes[p.id] = (e as Error).message
  } finally {
    busy[p.id] = false
  }
}

// number reads a limit field: '' is the default (fallback), anything else a
// whole number.
function number(ev: Event, fallback: number): number {
  const raw = (ev.target as HTMLInputElement).value.trim()
  if (raw === '') return fallback
  const n = Number(raw)
  return Number.isInteger(n) ? n : NaN
}

function setMode(p: ProjectView, ev: Event) {
  void save(p, { autonomy: (ev.target as HTMLSelectElement).value as AutonomyMode })
}

function setLimit(p: ProjectView, field: 'max_auto_depth', ev: Event) {
  // An empty hop limit follows the mode again (-1).
  const value = number(ev, -1)
  if (Number.isNaN(value)) {
    notes[p.id] = t("error.autonomy")
    return
  }
  void save(p, { [field]: value })
}

const depthShown = (p: ProjectView) => (p.autonomy!.max_auto_depth_default ? '' : String(p.autonomy!.max_auto_depth))
const depthDefault = (p: ProjectView) => fmt("autonomy.depth.default", {
  value: p.autonomy!.max_auto_depth === 0 ? t("autonomy.depth.unlimited") : String(p.autonomy!.max_auto_depth),
})
</script>

<template>
  <section
    id="autonomy"
    class="settings-card flex flex-col gap-2"
    data-settings-card="autonomy"
    data-own-request
    aria-labelledby="settings_autonomy_title"
  >
    <h2 id="settings_autonomy_title">
      {{ t("autonomy.title") }}
    </h2>
    <p
      v-if="!project"
      class="hint"
    >
      {{ t("autonomy.intro") }}
    </p>
    <USwitch
      v-if="!project"
      id="stop_all"
      :model-value="stopAll"
      :label="t('autonomy.stop.label')"
      :disabled="stopBusy"
      color="error"
      class="check"
      @update:model-value="(v: boolean) => setStop(v)"
    />
    <p
      v-if="!project"
      class="hint"
    >
      {{ t("autonomy.stop.hint") }}
    </p>
    <p
      v-if="!project && stopAll"
      id="stop_all_on"
      class="hint warn"
      role="status"
    >
      {{ t("autonomy.stop.on") }}
    </p>
    <p
      v-if="!project && stopText"
      class="hint warn"
      role="status"
    >
      {{ stopText }}
    </p>
    <p
      v-if="project && !list.length"
      id="autonomy_none"
      class="hint"
    >
      {{ t("autonomy.none") }}
    </p>
    <p
      v-if="!project && list.length"
      id="autonomy_local_hint"
      class="hint"
    >
      {{ t("autonomy.local.hint") }}
    </p>
    <!-- What the modes and the limit mean, once for every project below. -->
    <ul
      v-if="list.length"
      id="autonomy_modes"
      class="flex flex-col gap-1"
    >
      <li
        v-for="m in MODES"
        :key="m"
        class="hint"
      >
        {{ t("autonomy.mode." + m + ".hint") }}
      </li>
      <li class="hint">
        {{ t("autonomy.depth.label") }}: {{ t("autonomy.depth.hint") }}
      </li>
    </ul>
    <ul class="flex flex-col gap-2">
      <li
        v-for="p in list"
        :key="p.id"
        class="autonomy-project"
        :data-autonomy="p.id"
      >
        <UCollapsible
          :open="opened[p.id] ?? !!project"
          :unmount-on-hide="false"
          @update:open="(v: boolean) => { opened[p.id] = v }"
        >
          <button
            type="button"
            class="autonomy-head"
          >
            <span class="min-w-0 flex-1 wrap-anywhere font-semibold text-highlighted">{{ p.display || p.id }}</span>
            <span class="autonomy-now hint">{{ t("autonomy.mode." + p.autonomy!.mode) }}</span>
            <span
              v-if="p.autonomy!.stopped"
              class="hint warn"
            >{{ t('inbox.agents.doing.paused') }}</span>
            <UIcon
              :name="icon((opened[p.id] ?? !!project) ? 'collapse' : 'expand')"
              class="size-4 flex-none"
            />
          </button>
          <template #content>
            <div class="flex flex-col gap-2 px-3 py-2">
              <p
                v-if="!project"
                class="flex flex-wrap items-center gap-2"
              >
                <span
                  v-if="p.autonomy!.stopped"
                  class="hint warn"
                  role="status"
                >{{ t('inbox.project_pause.banner') }}</span>
                <UButton
                  class="autonomy-stop"
                  type="button"
                  size="sm"
                  color="neutral"
                  variant="outline"
                  :label="t(p.autonomy!.stopped ? 'inbox.project_pause.resume' : 'inbox.project_pause.pause')"
                  :aria-pressed="p.autonomy!.stopped ? 'true' : 'false'"
                  :disabled="busy[p.id]"
                  @click="setStopped(p, !p.autonomy!.stopped)"
                />
              </p>
              <label class="field"><span>{{ t("autonomy.mode.label") }}</span>
                <select
                  class="native-select autonomy-mode"
                  :value="p.autonomy!.mode"
                  :disabled="busy[p.id]"
                  @change="setMode(p, $event)"
                >
                  <option
                    v-for="m in MODES"
                    :key="m"
                    :value="m"
                  >{{ t("autonomy.mode." + m) }}</option>
                </select>
              </label>
              <label class="field"><span>{{ t("autonomy.depth.label") }}</span><UInput
                class="autonomy-depth"
                type="number"
                min="0"
                max="250"
                step="1"
                :model-value="depthShown(p)"
                :placeholder="String(p.autonomy!.max_auto_depth)"
                :disabled="busy[p.id]"
                @change="setLimit(p, 'max_auto_depth', $event)"
              /></label>
              <p class="hint">
                {{ depthDefault(p) }}
              </p>
              <p
                v-if="notes[p.id]"
                class="autonomy-note text-sm"
                role="status"
              >
                {{ notes[p.id] }}
              </p>
            </div>
          </template>
        </UCollapsible>
      </li>
    </ul>
  </section>
</template>

<style scoped>
.field { display: flex; flex-direction: column; gap: 0.35rem; font-size: 0.9rem; }
.check { font-size: 0.9rem; }
.autonomy-project { border: 1px solid var(--ui-border); border-radius: calc(var(--ui-radius) * 1.5); }
.autonomy-head { display: flex; flex-wrap: wrap; align-items: center; gap: 0 0.75rem; width: 100%; padding: 0.5rem 0.75rem; font-size: 0.9rem; text-align: left; cursor: pointer; }
.native-select {
  padding: 0.375rem 0.625rem; border-radius: calc(var(--ui-radius) * 1.5); font: inherit; font-size: 0.875rem;
  background: var(--ui-bg); color: var(--ui-text-highlighted); border: 0; box-shadow: inset 0 0 0 1px var(--ui-border-accented);
}
.native-select:focus-visible { outline: 2px solid var(--ui-primary); outline-offset: 0; }
</style>
