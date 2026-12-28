import { describe, expect, it } from 'vitest'
import { sanitizeHeaderButtonUrl } from './headerButtonUrl'

describe('sanitizeHeaderButtonUrl', () => {
  it.each([
    '/',
    '/帮助?topic=a%40b#%E5%85%A5%E9%97%A8',
    '/docs?url=https://example.com',
    'https://t.me/example',
    'http://localhost:3000/settings',
    'HTTPS://[::1]:443/docs',
  ])('retains valid destinations: %s', (url) => {
    expect(sanitizeHeaderButtonUrl(' ' + url + ' ')).toBe(url)
  })

  it.each([
    'mailto:info@example.com',
    'javascript:void(0)',
    'https:///example.com/',
    'https://example.com:/',
    'https://example.com:70000/',
    'https://user:secret@example.com/',
    'https://example.com/invalid%2',
    'https://example.com/#invalid%2',
    '//example.com',
    '/%2Fexample.com',
    '/%5Cexample.com',
    '/\\example.com',
    '/help\tpage',
    '/help\u0085page',
    '/%FF',
  ])('rejects invalid destinations: %s', (url) => {
    expect(sanitizeHeaderButtonUrl(url)).toBe('')
  })
})
