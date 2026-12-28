import { mount } from '@vue/test-utils'
import { describe, expect, it } from 'vitest'
import AnnouncementContent from '../AnnouncementContent.vue'

describe('AnnouncementContent', () => {
  it('defaults existing content to Markdown with hard breaks, mixed HTML and GFM', () => {
    const wrapper = mount(AnnouncementContent, {
      props: {
        content: 'First line\nSecond line\n\n<div><em>Mixed HTML</em></div>\n\n| Plan |\n| --- |\n| Basic |\n\n- [x] Done'
      }
    })

    expect(wrapper.find('p br').exists()).toBe(true)
    expect(wrapper.get('.markdown-body div em').text()).toBe('Mixed HTML')
    expect(wrapper.get('table td').text()).toBe('Basic')
    const checkbox = wrapper.get<HTMLInputElement>('input[type=checkbox]')
    expect(checkbox.element.checked).toBe(true)
    expect(checkbox.element.disabled).toBe(true)
  })

  it('renders common HTML tags and safe links and raster image references', () => {
    const uploadedImage = '/api/v1/announcements/images/' + 'a'.repeat(64) + '.png'
    const wrapper = mount(AnnouncementContent, {
      props: {
        content: '<h2>Heading</h2><p>**literal** <strong>bold</strong></p>' +
          '<details open><summary>Details</summary><p>Text</p></details>' +
          '<a href="/help">Help</a><a href="mailto:team@example.com">Contact</a>' +
          '<img src="' + uploadedImage + '" alt="Uploaded">' +
          '<img src="https://example.test/picture.png" alt="External">',
        format: 'html'
      }
    })

    expect(wrapper.get('h2').text()).toBe('Heading')
    expect(wrapper.get('p').text()).toBe('**literal** bold')
    expect(wrapper.get('details[open] summary').text()).toBe('Details')
    expect(wrapper.get('a[href="/help"]').text()).toBe('Help')
    expect(wrapper.get('a[href="mailto:team@example.com"]').text()).toBe('Contact')
    expect(wrapper.get('img[alt=Uploaded]').attributes('src')).toBe(uploadedImage)
    expect(wrapper.get('img[alt=External]').attributes('referrerpolicy')).toBe('no-referrer')
  })

  it('resolves relative links and images against the site root on different routes', async () => {
    const originalLocation = window.location.href
    try {
      window.history.replaceState(null, '', '/admin/announcements/edit')
      const content = '[Guide](docs/start?lang=en#install) [Root](/docs) [Jump](#install)\n\n' +
        '[Query](?view=guide) [Absolute](https://example.test/docs)\n\n' +
        '![Image](../images/picture.png) ![Image 2](/images/second.png)'
      const wrapper = mount(AnnouncementContent, { props: { content } })
      const links = ['/docs/start?lang=en#install', '/docs', '#install', '/?view=guide', 'https://example.test/docs']

      expect(wrapper.findAll('a').map(link => link.attributes('href'))).toEqual(links)
      expect(wrapper.findAll('img').map(image => image.attributes('src'))).toEqual([
        '/images/picture.png', '/images/second.png'
      ])
      expect(wrapper.find('a[target]').exists()).toBe(false)

      window.history.replaceState(null, '', '/dashboard/settings')
      await wrapper.setProps({ content: content + '\n' })
      expect(wrapper.findAll('a').map(link => link.attributes('href'))).toEqual(links)
      expect(wrapper.get('img[alt="Image"]').attributes('src')).toBe('/images/picture.png')
    } finally {
      window.history.replaceState(null, '', originalLocation)
    }
  })

  it('opens navigable preview links in another tab and preserves fragment links', () => {
    const wrapper = mount(AnnouncementContent, {
      props: {
        content: '<a href="guide" target="_self">Guide</a> <a href="/guide">Root</a> ' +
          '<a href="https://example.test/guide">External</a> <a href="//example.test/guide">Host</a> ' +
          '<a href="#section" target="_blank">Section</a> <a href="mailto:team@example.test">Email</a> ' +
          '<a href="data:text/plain,hello" target="_blank">Filtered</a>',
        format: 'html',
        preview: true
      }
    })

    const links = wrapper.findAll('a')
    for (const link of links.slice(0, 4)) {
      expect(link.attributes('target')).toBe('_blank')
      expect(link.attributes('rel')).toBe('noopener noreferrer')
    }
    expect(links[0].attributes('href')).toBe('/guide')
    expect(links[3].attributes('href')).toBe('//example.test/guide')
    expect(links[4].attributes()).toEqual({ href: '#section' })
    expect(links[5].attributes()).toEqual({ href: 'mailto:team@example.test' })
    expect(links[6].attributes()).toEqual({})
  })

  it.each(['markdown', 'html'] as const)('filters unsafe markup in %s content', (format) => {
    const wrapper = mount(AnnouncementContent, {
      props: {
        content: '<script type="text/plain">Hidden</script><style>body { display: none; }</style>' +
          '<iframe src="https://example.test/"></iframe><form><input type="text"></form><svg></svg>' +
          '<p class="fixed" style="position: fixed" id="app" data-editor="true">Safe text</p>' +
          '<a href="data:text/plain,download" target="_blank" ping="https://example.test/">Link</a>' +
          '<img alt="Unsupported image URL" src="data:image/png;base64,AA=="' +
          ' srcset="https://example.test/large.png 2x" onerror="return false">',
        format
      }
    })

    expect(wrapper.find('script, style, iframe, form, input, svg').exists()).toBe(false)
    expect(wrapper.text()).not.toContain('Hidden')
    expect(wrapper.get('p').attributes()).toEqual({})
    expect(wrapper.get('a').attributes()).toEqual({})
    expect(wrapper.get('img').attributes()).toEqual({
      alt: 'Unsupported image URL',
      loading: 'lazy',
      referrerpolicy: 'no-referrer'
    })
  })

  it('offers an inert inline summary with block and line separators', () => {
    const wrapper = mount(AnnouncementContent, {
      props: {
        content: '<h2>Title</h2><p>Line <strong>one</strong><br>Line <a href="/other">two</a></p>' +
          '<img src="/image.png" alt="Image"><p>&lt;literal&gt;</p>',
        format: 'html',
        summary: true
      },
      attrs: { class: 'block truncate' }
    })

    expect(wrapper.element.tagName).toBe('SPAN')
    expect(wrapper.classes()).toContain('truncate')
    expect(wrapper.element.childElementCount).toBe(0)
    expect(wrapper.text()).toBe('Title Line one Line two <literal>')
  })

  it('limits long summaries without splitting supplementary characters', () => {
    const text = '𠮷'.repeat(160)
    const wrapper = mount(AnnouncementContent, { props: { content: text + ' end', summary: true } })
    expect(wrapper.text()).toBe(text + '…')
  })
})
