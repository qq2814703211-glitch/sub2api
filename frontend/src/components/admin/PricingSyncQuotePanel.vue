<template>
  <div class="min-w-0 rounded-lg border border-gray-200 bg-gray-50 p-3 text-xs text-gray-700 dark:border-dark-700 dark:bg-dark-900 dark:text-gray-300" :data-testid="`pricing-quote-${kind}`">
    <h3 class="text-sm font-semibold text-gray-900 dark:text-white">{{ text(`quote.${kind}`) }}</h3>
    <p v-if="kind === 'effective' && quote" class="mt-1 text-gray-600 dark:text-gray-300">{{ text('effectivePriceHint') }}</p>
    <p v-if="effectiveMode || revision || manualPolicy" class="mt-1 flex flex-wrap items-baseline gap-x-2 gap-y-0.5">
      <span v-if="effectiveMode">{{ text(`quoteMode.${effectiveMode}`) }}</span>
      <code v-if="revision" class="min-w-0 break-all">{{ revision }}</code>
      <span v-if="manualPolicy">{{ text(manualPolicy) }}</span>
    </p>
    <section
      v-if="kind === 'effective' && (currentPrice || quote?.windows?.length)"
      class="mt-3 min-w-0 rounded-md border border-gray-200 bg-white p-2 dark:border-dark-700 dark:bg-dark-800"
      data-testid="pricing-current-price"
    >
      <h4 class="font-semibold text-gray-900 dark:text-white">{{ timeText(currentStale && currentPrice ? 'lastPrice' : 'currentPrice') }}</h4>
      <p v-if="currentPrice?.error" class="mt-1 break-words text-amber-700 dark:text-amber-300" role="status">{{ currentPrice.error }}</p>
      <template v-else-if="currentPrice && quote">
        <p v-if="currentPeriod" class="mt-1 break-words" data-testid="pricing-current-period">{{ currentPeriod }}</p>
        <p v-if="evaluatedAt" class="mt-1 text-gray-600 dark:text-gray-300">
          {{ timeText('evaluatedAt') }} <time :datetime="evaluatedAt">{{ readableTime(evaluatedAt) }}</time>
        </p>
        <p v-if="currentPrice.valid_until" class="mt-1 text-gray-600 dark:text-gray-300">
          {{ timeText('validUntil') }}
          <time :datetime="currentPrice.valid_until" data-testid="pricing-current-valid-until">{{ readableTime(currentPrice.valid_until) }}</time>
        </p>
        <dl v-if="Object.keys(currentPrice.rates ?? {}).length" class="mt-2 space-y-1 border-t border-gray-200 pt-2 dark:border-dark-700">
          <div v-for="(rate, field) in currentPrice.rates" :key="field" class="flex flex-wrap justify-between gap-x-2 gap-y-0.5">
            <dt class="min-w-0 break-words">{{ label(field) }}</dt>
            <dd class="min-w-0 break-words font-mono">{{ amount(field, rate) }}</dd>
          </div>
        </dl>
      </template>
      <p v-else class="mt-1 text-gray-600 dark:text-gray-300">{{ timeText('currentUnavailable') }}</p>
    </section>
    <p v-if="!quote" class="mt-2 text-gray-600 dark:text-dark-300">{{ text(`empty.${kind}`) }}</p>
    <template v-else>
      <p class="mt-1">{{ text(`mode.${quote.billing_mode}`) }}</p>
      <p v-if="quote.provider" class="mt-1 break-words">{{ text('provider') }}: {{ quote.provider }}</p>
      <p v-if="quote.source_url" class="mt-1 break-all">{{ t('admin.modelPricingSync.pricingSource.sourceUrl') }}: <code>{{ quote.source_url }}</code></p>
      <p v-if="quote.evidence" class="mt-1 break-all">{{ text('evidence') }}: <code>{{ quote.evidence }}</code></p>
      <p v-if="quote.verified_at && !quote.verified_at.startsWith('0001-01-01')" class="mt-1">{{ text('verifiedAt') }}: <time :datetime="quote.verified_at">{{ quote.verified_at }}</time></p>
      <dl v-for="(group, index) in groups" :key="index" class="mt-2 space-y-1 border-t border-gray-200 pt-2 dark:border-dark-700">
        <div v-if="group.label" class="flex flex-wrap items-baseline gap-x-2 gap-y-1">
          <span class="min-w-0 break-words font-medium">{{ group.label }}</span>
          <span v-if="group.active" class="font-medium text-primary-700 dark:text-primary-300" data-testid="pricing-current-window-active">{{ timeText('active') }}</span>
        </div>
        <div v-for="field in group.fields" :key="field" class="flex flex-wrap justify-between gap-x-2 gap-y-0.5">
          <dt class="min-w-0 break-words">{{ label(field) }}</dt>
          <dd class="min-w-0 break-words font-mono">{{ amount(field, group.rates[field]) }}</dd>
        </div>
      </dl>
    </template>
  </div>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import { useI18n } from 'vue-i18n'
import { getRateUnit, MANUAL_EXTRA_FIELDS, MANUAL_RATE_KEYS, MANUAL_TOKEN_FIELDS, MANUAL_UNIT_FIELDS, type PriceSyncQuote, type PricingCurrentPrice, type PricingQuoteRates } from '@/api/admin/modelPricingSync'
import { formatDateTime } from '@/utils/format'

type QuoteWindow = NonNullable<PriceSyncQuote['windows']>[number] & { multiplier?: number }
type Quote = Pick<PriceSyncQuote, 'currency' | 'billing_mode' | 'rates'> & Partial<Omit<PriceSyncQuote, 'windows'>> & { windows?: QuoteWindow[] }
const props = defineProps<{
  kind: 'auto' | 'manual' | 'effective'
  quote?: Quote | null
  effectiveMode?: 'auto' | 'manual'
  manualPolicy?: 'autoRestore' | 'manualPinned'
  manualUnits?: boolean
  revision?: string
  currentPrice?: PricingCurrentPrice
  currentStale?: boolean
  evaluatedAt?: string
}>()
const { t } = useI18n()
const prefix = 'admin.modelPricingSync'
const text = (key: string) => t(`${prefix}.v2.${key}`)
const timeText = (key: string) => text(`timeWindows.${key}`)
const activeIndex = computed(() => props.currentStale || props.currentPrice?.error ? undefined : props.currentPrice?.window_index)
const currentWindow = computed(() => props.quote?.windows?.[props.currentPrice?.window_index ?? -1])
const currentPeriod = computed(() => {
  if (props.currentPrice?.window_index === -1) return timeText(props.quote?.windows?.length ? 'basePrice' : 'standardPrice')
  return currentWindow.value ? windowLabel(currentWindow.value) : ''
})
const groups = computed(() => {
  const quote = props.quote
  if (!quote) return []
  const rates = quote.rates ?? {}
  const baseFields = quote.billing_mode === 'token'
    ? MANUAL_TOKEN_FIELDS.map((key) => MANUAL_RATE_KEYS[key])
    : [MANUAL_RATE_KEYS[MANUAL_UNIT_FIELDS[quote.billing_mode]]]
  return [
    { label: quote.windows?.length ? timeText('basePrice') : '', rates, fields: [...new Set([...baseFields, ...Object.keys(rates)])], active: Boolean(quote.windows?.length && activeIndex.value === -1) },
    ...(quote.tiers ?? []).map((tier) => ({
      label: `${text('contextTier')} ${tier.inclusive ? '≥' : '>'} ${tier.threshold} tokens`,
      rates: tier.rates, fields: Object.keys(tier.rates), active: false
    })),
    ...(quote.windows ?? []).map((window, index) => ({
      label: windowLabel(window),
      rates: window.rates, fields: Object.keys(window.rates), active: index === activeIndex.value
    }))
  ]
})

function windowLabel(window: QuoteWindow) {
  return [
    `${window.start}–${window.end} (${window.timezone})`,
    window.end < window.start ? timeText('overnight') : '',
    window.weekdays?.length ? window.weekdays.map((day) => text(`day.${day}`)).join(', ') : timeText('everyDay'),
    window.exclude_cn_holidays ? text('excludeHolidays') : '',
    window.multiplier === undefined ? '' : `×${window.multiplier}`
  ].filter(Boolean).join(' · ')
}

function readableTime(iso: string) {
  const timezone = currentWindow.value?.timezone ?? props.quote?.windows?.[0]?.timezone ?? 'UTC'
  try {
    return formatDateTime(iso, {
      timeZone: timezone, year: 'numeric', month: '2-digit', day: '2-digit',
      hour: '2-digit', minute: '2-digit', hourCycle: 'h23', timeZoneName: 'shortOffset'
    }) || iso
  } catch {
    return iso
  }
}

function label(field: string) {
  const extra = MANUAL_EXTRA_FIELDS.find(({ key }) => MANUAL_RATE_KEYS[key] === field)
  if (extra && field !== 'output_cost_per_image') return t(`${prefix}.pricingSource.extra.${extra.key}`)
  const key = `${prefix}.fields.${field}`
  const value = t(key)
  return value === key ? field : value
}

function amount(field: string, value: PricingQuoteRates[string] | undefined) {
  if (value === null) return text('unknownRate')
  if (value === undefined) return text('unsetRate')
  const unit = getRateUnit(field)
  const perMillion = !props.manualUnits && (unit === 'token' || unit === 'storage')
  const amount = perMillion ? Number((value * 1e6).toPrecision(15)) : value
  const currency = props.quote?.currency === 'SITE' ? text('siteCurrency') : props.quote?.currency
  return `${amount} ${currency}${unit ? ` / ${text(`unit.${unit}`)}` : ''}`
}
</script>
