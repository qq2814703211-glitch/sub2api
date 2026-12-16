import { describe, expect, it } from 'vitest'
import {
  ensureLocaleCatalog,
  hasLocaleCatalog,
  registerCatalogLoader,
  setLocale,
  subscribeCatalogChange,
  translate,
} from '../../../../toonflow/upstream/packages/i18n/src/index'
import { loadCoreLocaleCatalog } from '../../../../toonflow/runtime/pluginI18nLoader'

registerCatalogLoader(loadCoreLocaleCatalog)

describe('Toonflow core i18n lazy locale catalogs', () => {
  it('loads non-default locales on demand and notifies subscribers once', async () => {
    expect(hasLocaleCatalog('ja')).toBe(false)
    let changes = 0
    const unsubscribe = subscribeCatalogChange(() => { changes += 1 })
    try {
      setLocale('ja')
      expect(translate('插件市场')).toBe('插件市场')
      await expect(ensureLocaleCatalog('ja')).resolves.toBeUndefined()
      expect(hasLocaleCatalog('ja')).toBe(true)
      expect(changes).toBe(1)
      expect(translate('插件市场')).toBe('プラグインマーケット')
    } finally {
      unsubscribe()
      setLocale('zh-CN')
    }
  })

  it('keeps zh-CN on source text without loading any catalog', async () => {
    setLocale('zh-CN')
    expect(hasLocaleCatalog('zh-CN')).toBe(true)
    await ensureLocaleCatalog('zh-CN')
    expect(translate('快捷生图')).toBe('快捷生图')
  })
})
