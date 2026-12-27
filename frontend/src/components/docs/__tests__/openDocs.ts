import { mount, flushPromises } from '@vue/test-utils'
import { createPinia } from 'pinia'
import { createMemoryHistory, createRouter, RouterView } from 'vue-router'
import { i18n, setLocale } from '@/i18n'
import router from '@/router'
import { useAppStore } from '@/stores/app'

export async function openDocs(url: string, locale = 'zh', base = 'https://gateway.test/edge/v1/') {
  const history = createRouter({ history: createMemoryHistory(), routes: router.options.routes })
  const pinia = createPinia()
  useAppStore(pinia).apiBaseUrl = base
  await setLocale(locale)
  await history.push(url)
  const wrapper = mount(RouterView, { global: { plugins: [pinia, i18n, history] } })
  await flushPromises()
  return { wrapper, history }
}
