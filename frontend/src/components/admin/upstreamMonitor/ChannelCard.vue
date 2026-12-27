<template>
  <article class="card relative flex min-w-0 flex-col p-4 transition-shadow hover:shadow-md">
    <button
      type="button"
      aria-haspopup="dialog"
      class="flex-1 text-left after:absolute after:inset-0 after:rounded-xl focus-visible:after:ring-2 focus-visible:after:ring-primary-500"
      @click="emit('open')"
    >
      <strong class="block break-all">{{ item.display_name || item.name }}</strong>
      <span class="mt-4 grid grid-cols-2 gap-3 text-sm">
        <span>
          {{ label('current') }}
          <b class="mt-1 block break-all text-base tabular-nums">{{ money(item.balance) }}</b>
        </span>
        <span>
          {{ label('today') }}
          <b class="mt-1 block break-all text-base tabular-nums">{{ money(item.today_spent) }}</b>
        </span>
      </span>
    </button>
    <div class="mt-4 flex flex-wrap gap-2 border-t border-gray-200 pt-3 dark:border-gray-700">
      <button
        v-for="action in actions"
        :key="action"
        type="button"
        class="btn btn-secondary btn-sm relative"
        :data-edit="action === 'edit' ? '' : undefined"
        :data-toggle="action === 'toggle' ? '' : undefined"
        :disabled="busy"
        @click="emit('act', action)"
      >
        {{
          action === 'toggle'
            ? label(item.monitor_enabled ? 'pause' : 'resume')
            : action === 'refresh'
              ? label(action)
              : t('common.' + action)
        }}
      </button>
    </div>
  </article>
</template>
<script setup lang="ts">
import type { Summary } from '@/api/admin/upstreamMonitor'
import { useMonitorText } from './presentation'
defineProps<{ item: Summary; busy: boolean }>()
const actions = ['refresh', 'edit', 'toggle', 'delete'] as const
const emit = defineEmits<{ open: []; act: [action: (typeof actions)[number]] }>()
const { label, money, t } = useMonitorText()
</script>
