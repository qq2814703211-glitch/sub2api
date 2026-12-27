<template>
  <section class="card min-w-0 p-5" data-balances>
    <h2 class="font-semibold">{{ label('current') }}</h2>
    <div class="my-3 flex flex-wrap gap-3 text-xl font-semibold tabular-nums">
      <span v-for="sum in sums" :key="sum">{{ sum }}</span>
      <span v-if="!sums.length">{{ label('noData') }}</span>
    </div>
    <p v-if="sums.length && items.some((i) => i.balance.value === null)" class="mb-2 text-sm">
      {{ label('partial') }}
    </p>
    <dl class="max-h-64 space-y-3 overflow-y-auto text-sm">
      <div
        v-for="item in items"
        :key="item.channel_id"
        class="flex flex-wrap justify-between gap-1"
      >
        <dt class="break-all">{{ item.channel_name }}</dt>
        <dd class="tabular-nums">{{ money(item.balance) }}</dd>
      </div>
    </dl>
  </section>
</template>
<script setup lang="ts">
import { computed } from 'vue'
import type { Overview } from '@/api/admin/upstreamMonitor'
import { totals, useMonitorText } from './presentation'
const props = defineProps<{ items: Overview['current_balances'] }>()
const sums = computed(() => totals(props.items))
const { label, money } = useMonitorText()
</script>
