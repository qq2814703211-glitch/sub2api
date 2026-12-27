import { computed } from 'vue'
import { useRoute } from 'vue-router'
import { useI18n } from 'vue-i18n'
import { clients } from '@/data/agentSetupGuides'
import { docLink } from '@/utils/docsUrl'

export function useDocsClient() {
  const route = useRoute()
  const { locale } = useI18n()
  const catalog = computed(() => clients((zh, en) => locale.value === 'zh' ? zh : en))
  const legacy = computed(() => catalog.value.find(c => c.id === route.query.page)?.id)
  const requested = computed(() => legacy.value || route.query.agent)
  const mobile = computed(() => {
    const chosen = catalog.value.find(c => c.id === requested.value)
    if (chosen) return !!chosen.platforms
    if (route.hash.startsWith('#mobile-')) return true
    if (route.hash === '#site-ccswitch-workflow' || route.hash === '#troubleshooting') return false
    if (route.query.device) return route.query.device === 'mobile'
    return window.matchMedia?.('(max-width: 640px)').matches ?? false
  })
  const options = computed(() => catalog.value.filter(c => !!c.platforms === mobile.value))
  const client = computed(() => options.value.find(c => c.id === requested.value) ?? options.value[0])
  const mode = computed(() => client.value.modes.find(m => m === route.query.protocol) ?? client.value.modes[0])
  const os = computed(() => route.query.os === 'cmd' || route.query.os === 'powershell' ? route.query.os : 'unix')
  function setupLink(anchor: string) {
    const to = docLink('agent-setup', anchor, client.value.id)
    return { ...to, query: { ...to.query, os: mobile.value ? undefined : os.value, protocol: mode.value } }
  }
  return { legacy, mobile, options, client, mode, os, setupLink }
}
