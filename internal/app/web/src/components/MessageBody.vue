<script setup lang="ts">
import { computed } from 'vue'
import { renderMarkdown } from '@/lib/markdown'

// The text of a message: an agent's as Markdown, a person's as typed. Its own
// component, so a chat's refresh renders only the texts that changed.
const props = defineProps<{ text: string; markdown: boolean }>()
const html = computed(() => (props.markdown ? renderMarkdown(props.text) : ''))
</script>

<template>
  <!-- eslint-disable vue/no-v-html -- renderMarkdown escapes raw HTML -->
  <div
    v-if="markdown"
    class="msg-body md"
    v-html="html"
  />
  <!-- eslint-enable vue/no-v-html -->
  <pre
    v-else
    class="msg-body"
  >{{ text }}</pre>
</template>
