import DOMPurify from 'dompurify'
import { Marked } from 'marked'
import { buildApiUrl } from '@/api/url'
import type { AnnouncementContentFormat } from '@/types'

const markdown = new Marked({ async: false, breaks: true, gfm: true })
const allowedTags = [
  'a', 'abbr', 'b', 'blockquote', 'br', 'caption', 'cite', 'code', 'dd', 'del', 'details',
  'div', 'dl', 'dt', 'em', 'figcaption', 'figure', 'h1', 'h2', 'h3', 'h4', 'h5', 'h6',
  'hr', 'i', 'img', 'input', 'kbd', 'li', 'mark', 'ol', 'p', 'pre', 'q', 's', 'samp', 'small',
  'span', 'strong', 'sub', 'summary', 'sup', 'table', 'tbody', 'td', 'tfoot', 'th', 'thead',
  'tr', 'u', 'ul', 'var', 'wbr'
]
const allowedAttributes = [
  'align', 'alt', 'checked', 'colspan', 'disabled', 'height', 'href', 'open', 'reversed',
  'rowspan', 'scope', 'src', 'start', 'title', 'type', 'width'
]
const summarySeparators = [
  'blockquote', 'br', 'caption', 'dd', 'div', 'dt', 'figcaption', 'figure', 'h1', 'h2',
  'h3', 'h4', 'h5', 'h6', 'hr', 'li', 'p', 'pre', 'summary', 'td', 'th'
].join(',')
const webProtocols = ['https:', 'http:']
const allowedLinkProtocols = [...webProtocols, 'mailto:', 'tel:']
const maxSummaryLength = 160

export function isUploadedAnnouncementImageURL(value: unknown): value is string {
  return typeof value === 'string' && /^\/api\/v1\/announcements\/images\/[0-9a-f]{64}\.(png|jpg|webp|gif)$/.test(value)
}

function resolveContentURL(value: string, root: URL, protocols: string[]) {
  const original = value.trim()
  if (!original) return null
  try {
    const url = new URL(original, root)
    if (!protocols.includes(url.protocol)) return null
    if (original.startsWith('#') || original.startsWith('/') || /^[a-z][a-z\d+.-]*:/i.test(original)) {
      return { href: original, protocol: url.protocol }
    }
    // Use an absolute URL if stripping the origin could change how the browser parses it.
    const href = url.origin === root.origin && !url.pathname.startsWith('//')
      ? url.href.slice(root.origin.length)
      : url.href
    return { href, protocol: url.protocol }
  } catch {
    return null
  }
}

export function renderAnnouncementContent(
  source: string,
  format: AnnouncementContentFormat = 'markdown',
  { summary = false, preview = false }: { summary?: boolean; preview?: boolean } = {}
): string {
  if (!source.trim()) return ''

  const html = format === 'html' ? source : markdown.parse(source, { async: false })
  const content = DOMPurify.sanitize(html, {
    RETURN_DOM_FRAGMENT: true,
    ALLOWED_TAGS: allowedTags,
    ALLOWED_ATTR: allowedAttributes,
    ALLOW_ARIA_ATTR: false,
    ALLOW_DATA_ATTR: false,
    ADD_FORBID_CONTENTS: ['form', 'object']
  })
  if (!content) return ''

  if (summary) {
    for (const element of content.querySelectorAll(summarySeparators)) {
      element.before(' ')
      element.after(' ')
    }
    const characters = Array.from((content.textContent ?? '').replace(/\s+/g, ' ').trim())
    return characters.length > maxSummaryLength
      ? characters.slice(0, maxSummaryLength).join('').trimEnd() + '…'
      : characters.join('')
  }

  const root = new URL('/', document.location.href)
  for (const link of content.querySelectorAll('a[href]')) {
    const url = resolveContentURL(link.getAttribute('href') ?? '', root, allowedLinkProtocols)
    if (!url) {
      link.removeAttribute('href')
      continue
    }
    link.setAttribute('href', url.href)
    if (preview && !url.href.startsWith('#') && webProtocols.includes(url.protocol)) {
      link.setAttribute('target', '_blank')
      link.setAttribute('rel', 'noopener noreferrer')
    }
  }

  for (const image of content.querySelectorAll('img')) {
    const url = resolveContentURL(image.getAttribute('src') ?? '', root, webProtocols)
    if (!url) {
      image.removeAttribute('src')
    } else {
      image.setAttribute('src', isUploadedAnnouncementImageURL(url.href) ? buildApiUrl(url.href) : url.href)
    }
    image.setAttribute('loading', 'lazy')
    image.setAttribute('referrerpolicy', 'no-referrer')
    if (!image.hasAttribute('alt')) image.setAttribute('alt', '')
  }

  // Support GFM task lists without adding editable controls to the host form.
  for (const input of content.querySelectorAll('input')) {
    if (input.type === 'checkbox') {
      input.disabled = true
    } else {
      input.remove()
    }
  }

  const container = document.createElement('template')
  container.content.append(content)
  return container.innerHTML
}
