// Panel calls stay on the console origin, even when inference has a separate host.
export function docsUrls(configured?: string | null, origin = window.location.origin) {
  let root = origin
  try {
    const url = new URL(configured?.trim() || origin)
    // This value also goes into terminal commands, not just href attributes.
    if (/^https?:$/.test(url.protocol) && !url.username && !url.password && !url.search && !url.hash
      && /^[/a-zA-Z0-9._~-]*$/.test(url.pathname)) {
      root = url.origin + url.pathname.replace(/(?:\/(?:api\/v1|v1beta|v1)\/*)+$|\/+$/g, '').replace(/\/+$/, '')
    }
  } catch { /* malformed site setting: keep the current origin */ }
  return { root, v1: `${root}/v1`, beta: `${root}/v1beta`, panel: `${origin}/api/v1` }
}

export type DocsUrls = ReturnType<typeof docsUrls>
export const docLink = (page: string, anchor = '', agent = '') => ({
  path: '/docs', query: { page, ...(agent ? { agent } : {}) }, hash: anchor ? `#${anchor}` : ''
})
