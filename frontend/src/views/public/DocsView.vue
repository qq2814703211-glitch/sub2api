<script setup lang="ts">
import { computed, ref, onMounted, onUnmounted, watch, nextTick } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useI18n } from 'vue-i18n'
import { setLocale } from '@/i18n'
import { useAppStore } from '@/stores/app'
import { useAuthStore } from '@/stores/auth'
import DocsCopy from '@/components/docs/DocsCopy.vue'
import { useDocsClient } from '@/composables/useDocsClient'
import { agentCommands } from '@/data/agentCommands'
import { isFeatureFlagEnabled, FeatureFlags } from '@/utils/featureFlags'
import { apiDocs } from '@/data/apiDocs'
import { docsUrls, docLink } from '@/utils/docsUrl'
import Icon from '@/components/icons/Icon.vue'
import DocsSearchModal from '@/components/docs/DocsSearchModal.vue'
import DocsCodeBlock from '@/components/docs/DocsCodeBlock.vue'
import AgentSetupGuide from '@/components/docs/AgentSetupGuide.vue'
import DocsIndex from '@/components/docs/DocsIndex.vue'
import DocsBreadcrumbs from '@/components/docs/DocsBreadcrumbs.vue'
import DocsMobileToc from '@/components/docs/DocsMobileToc.vue'
import DocsSectionNav from '@/components/docs/DocsSectionNav.vue'

const app = useAppStore()
const auth = useAuthStore()
const route = useRoute()
const router = useRouter()
const { t, locale } = useI18n()
const urls = computed(() => docsUrls(app.apiBaseUrl))
const pages = computed(() => apiDocs((zh, en) => locale.value === 'zh' ? zh : en, urls.value))
const { legacy, mobile, client, mode, os, setupLink } = useDocsClient()
const page = computed(() => pages.value.find(item => item.id === (legacy.value ? 'agent-setup' : route.query.page)) ?? pages.value[0])
const toc = computed(() => {
  const rows = page.value.sections.map(({ id, title }) => ({ id, title }))
  if (page.value.id !== 'agent-setup') return rows
  if (mobile.value) rows.push({ id: 'mobile-apps', title: t('docs.phones') })
  rows.push({ id: mobile.value ? 'mobile-quickstart' : 'site-ccswitch-workflow', title: t('docs.demo') },
    { id: 'verify', title: t('docs.verify') })
  if (agentCommands(client.value.id, os.value, urls.value.root, mode.value, '').length) {
    rows.push({ id: 'commands', title: t('docs.commands') })
  }
  if (mobile.value) rows.push({ id: 'mobile-protocols', title: t('docs.protocol') })
  rows.push({ id: mobile.value ? 'mobile-faq' : 'troubleshooting', title: t('docs.faq') })
  return rows
})
const dark = ref(document.documentElement.classList.contains('dark'))
function toggleTheme() {
  dark.value = document.documentElement.classList.toggle('dark')
  try { localStorage.setItem('theme', dark.value ? 'dark' : 'light') } catch { /* session only */ }
}
function endpoint(title: string) {
  const path = title.match(/(?:GET|POST) (\/(?:v1beta|v1|api\/v1)\/[^ ]+)/)?.[1]
  if (!path) return ''
  return path.startsWith('/api/v1/') ? location.origin + path : urls.value.root + path
}
const sections = computed(() => page.value.sections.map(part => ({ ...part, endpoint: endpoint(part.title) })))
const index = computed(() => pages.value.indexOf(page.value))
const active = ref('')
const article = ref<HTMLElement>()
function skipToArticle() {
  article.value?.focus({ preventScroll: true })
  article.value?.scrollIntoView?.({ block: 'start', behavior: 'instant' })
}
function syncSection() {
  const sections = toc.value.flatMap(({ id }) => article.value?.querySelector<HTMLElement>(`[id="${id}"]`) ?? [])
  const bottom = window.scrollY > 0 && window.innerHeight + window.scrollY >= document.documentElement.scrollHeight - 2
  const atTop = sections.filter(el => el.getBoundingClientRect().top <= 100)
  active.value = (bottom ? sections[sections.length - 1] : atTop[atTop.length - 1] ?? sections[0])?.id ?? ''
}
async function onNavigate() {
  await nextTick()
  const target = document.getElementById(route.hash.slice(1))
  if (target && article.value?.contains(target)) {
    if (target instanceof HTMLDetailsElement) target.open = true
    // The initial navigation can run before the application has mounted RouterView.
    target.scrollIntoView?.({ block: 'start', behavior: 'instant' })
  }
  syncSection()
}
watch(() => route.fullPath, onNavigate)
onMounted(() => {
  void onNavigate()
  window.addEventListener('scroll', syncSection, { passive: true })
})
onUnmounted(() => window.removeEventListener('scroll', syncSection))
function anchor(id: string) {
  return page.value.id === 'agent-setup' ? setupLink(id) : docLink(page.value.id, id)
}
function sectionUrl(id: string) {
  return new URL(router.resolve(anchor(id)).href, location.origin).href
}
function visible(path: string) {
  if (path === '/model-plaza') return isFeatureFlagEnabled(FeatureFlags.modelPlaza)
  if (path === '/purchase' || path === '/orders') {
    return !auth.isSimpleMode && (isFeatureFlagEnabled(FeatureFlags.payment)
      || (path === '/purchase' && isFeatureFlagEnabled(FeatureFlags.externalCardPurchase)))
  }
  return !auth.isSimpleMode || !['/docs/batch-image', '/usage'].includes(path)
}
</script>

<template>
  <div class="docs-center font-sans" :data-docs-theme="dark ? 'dark' : 'light'">
    <a class="docs-skip btn btn-primary" href="#docs-article" @click.prevent="skipToArticle">{{ t('docs.skip') }}</a>
    <header class="docs-header">
      <div class="row frame docs-header-row">
        <DocsMobileToc>
          <RouterLink class="sidebar-link docs-home-link" to="/home">{{ t('docs.home') }}</RouterLink>
          <DocsIndex :current="page" :pages="pages" />
          <DocsSectionNav labeled :items="toc" :active="active" :anchor="anchor" />
        </DocsMobileToc>
        <RouterLink to="/home" class="row docs-brand" :aria-label="app.siteName">
          <img :src="app.siteLogo || '/logo.svg'" alt="" width="36" height="36"><span>{{ app.siteName }}</span>
        </RouterLink>
        <RouterLink class="btn btn-ghost docs-guide-link" :to="docLink('agent-setup')">
          <Icon name="book" size="sm" />{{ t('docs.setup') }}
        </RouterLink>
        <div class="row docs-tools">
          <DocsSearchModal :pages="pages" :urls="urls" />
          <button type="button" class="btn btn-ghost btn-icon theme-switch" :aria-label="t('docs.theme')" :title="t('docs.theme')" :aria-pressed="dark" @click="toggleTheme">
            <Icon :name="dark ? 'sun' : 'moon'" size="sm" />
          </button>
          <button type="button" class="btn btn-ghost docs-language" @click="setLocale(locale === 'zh' ? 'en' : 'zh')">{{ t('docs.language') }}</button>
          <RouterLink class="btn btn-primary docs-account" :to="auth.isAuthenticated ? '/keys' : '/login'">
            {{ t(auth.isAuthenticated ? 'docs.keys' : 'docs.signin') }}
          </RouterLink>
        </div>
      </div>
    </header>
    <main class="frame docs-layout">
      <DocsIndex class="rail" :current="page" :pages="pages" />
      <article id="docs-article" ref="article" tabindex="-1">
        <div class="docs-title">
          <DocsBreadcrumbs :page="page" />
          <h1>{{ page.title }}</h1>
        </div>
        <details v-if="toc.length > 1" class="docs-inline-toc">
          <summary>{{ t('docs.sections') }}</summary>
          <DocsSectionNav :items="toc" :active="active" :anchor="anchor" />
        </details>
        <section v-for="part in sections" :id="part.id" :key="part.id" class="docs-section">
          <h2><RouterLink :to="anchor(part.id)">{{ part.title }}</RouterLink>
            <DocsCopy link :label="`${t('docs.link')} · ${part.title}`" :text="sectionUrl(part.id)" />
          </h2>
          <DocsCopy v-if="part.endpoint" class="copy-endpoint" :text="part.endpoint">
            <code>{{ part.endpoint }}</code>
          </DocsCopy>
          <p>{{ part.text }}</p>
          <AgentSetupGuide v-if="part.id === 'pick-your-agent'" :urls="urls" />
          <table v-if="part.fields">
            <thead><tr><th>{{ t(part.id === 'connection' ? 'docs.path' : 'docs.field') }}</th><th>{{ t(part.id === 'connection' ? 'docs.endpoint' : 'docs.value') }}</th></tr></thead>
            <tbody><tr v-for="(value, name) in part.fields" :key="name"><th scope="row">
              <DocsCopy small class="field-copy" :text="String(name)">{{ name }}</DocsCopy>
            </th><td>
              <DocsCopy v-if="part.id === 'connection'" small class="field-copy" :text="value">{{ value }}</DocsCopy>
              <template v-else>{{ value }}</template>
            </td></tr></tbody>
          </table>
          <DocsCodeBlock v-if="part.examples" :examples="part.examples" />
          <div v-if="part.links" class="row actions">
            <template v-for="(label, path) in part.links" :key="path">
              <RouterLink v-if="visible(path)" class="btn btn-secondary" :to="path">{{ label }} <Icon name="arrowRight" size="sm" /></RouterLink>
            </template>
          </div>
        </section>
        <footer class="docs-pagination">
          <RouterLink v-if="index" rel="prev" :to="docLink(pages[index-1].id)"><small>← {{ t('docs.back') }}</small>{{ pages[index-1].title }}</RouterLink>
          <RouterLink v-if="pages[index+1]" rel="next" :to="docLink(pages[index+1].id)"><small>{{ t('docs.next') }} →</small>{{ pages[index+1].title }}</RouterLink>
        </footer>
      </article>
      <DocsSectionNav class="rail" labeled :items="toc" :active="active" :anchor="anchor" />
    </main>
  </div>
</template>

<style src="@/components/docs/docs.css"></style>
