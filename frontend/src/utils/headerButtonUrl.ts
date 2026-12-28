/** Retain explicit HTTP(S) URLs and site-relative paths safe for a native href. */
export function sanitizeHeaderButtonUrl(value: string): string {
  const url = value.trim()
  if (/[\\\p{White_Space}\p{Cc}]/u.test(url)) return ''

  // Go's URL parser validates escapes in the path and fragment, while queries are kept raw.
  const fragmentStart = url.indexOf('#')
  const resource = fragmentStart === -1 ? url : url.slice(0, fragmentStart)
  const path = resource.split('?', 1)[0]
  const invalidEscape = /%(?![\da-f]{2})/i
  if (invalidEscape.test(path) || (fragmentStart !== -1 && invalidEscape.test(url.slice(fragmentStart + 1)))) return ''

  try {
    if (url.startsWith('/')) {
      const decoded = decodeURIComponent(path)
      return decoded.startsWith('//') || decoded.includes('\\') ? '' : url
    }

    const authority = /^https?:\/\/([^/?#]+)/i.exec(url)?.[1]
    if (!authority || authority.includes('@') || authority.endsWith(':')) return ''
    const parsed = new URL(url)
    return parsed.hostname && !parsed.username && !parsed.password ? url : ''
  } catch {
    return ''
  }
}
