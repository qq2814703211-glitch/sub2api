import { ref } from 'vue'

const preference = 'docs.http.language'
const language = ref('cURL')
try { language.value = localStorage.getItem(preference) || language.value } catch { /* private mode */ }

export function useDocsSyncTabs() {
  function select(name: string) {
    language.value = name
    try { localStorage.setItem(preference, name) } catch { /* keep the in-memory preference */ }
  }
  return { language, select }
}
