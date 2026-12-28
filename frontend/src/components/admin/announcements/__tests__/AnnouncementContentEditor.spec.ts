import { flushPromises, mount } from '@vue/test-utils'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { defineComponent, h, ref } from 'vue'
import AnnouncementContentEditor from '../AnnouncementContentEditor.vue'
import { apiClient } from '@/api/client'
import type { AnnouncementContentFormat } from '@/types'

vi.mock('@/api/client', () => ({ apiClient: { post: vi.fn() } }))
vi.mock('vue-i18n', () => ({ useI18n: () => ({ t: (key: string) => key.split('.').pop() }) }))

const post = vi.mocked(apiClient.post)
const url = '/api/v1/announcements/images/' + 'b'.repeat(64) + '.png'
const png = new File(['image'], 'notice.png', { type: 'image/png' })

function mountEditor(text = '', editingFormat: AnnouncementContentFormat = 'markdown') {
  const modelValue = ref(text)
  const format = ref(editingFormat)
  const wrapper = mount(defineComponent({
    setup: () => () => h(AnnouncementContentEditor, {
      modelValue: modelValue.value,
      format: format.value,
      'onUpdate:modelValue': value => { modelValue.value = value },
      'onUpdate:format': value => { format.value = value }
    })
  }))
  return { wrapper, modelValue }
}

function clipboardEvent(files: File[], items: Partial<DataTransferItem>[] = []) {
  const event = new Event('paste', { bubbles: true, cancelable: true })
  Object.defineProperty(event, 'clipboardData', { value: { files, items } })
  return event
}

afterEach(() => vi.resetAllMocks())

describe('AnnouncementContentEditor', () => {
  it('switches syntax without rewriting the draft and previews with the shared renderer', async () => {
    const { wrapper, modelValue } = mountEditor('**Bold**')
    const fieldLabel = wrapper.get('label[for$="-source"]')
    expect(fieldLabel.attributes('for')).toBe(wrapper.get('textarea').attributes('id'))
    await wrapper.get('button[aria-controls]').trigger('click')
    expect(wrapper.get('.announcement-content strong').text()).toBe('Bold')

    await wrapper.get('select').setValue('html')
    expect(modelValue.value).toBe('**Bold**')
    expect(wrapper.find('.announcement-content strong').exists()).toBe(false)
    expect(wrapper.get('.announcement-content').text()).toBe('**Bold**')

    await wrapper.get('textarea').setValue('<strong>Preview</strong><style>body { display: none; }</style>')
    expect(wrapper.get('.announcement-content strong').text()).toBe('Preview')
    expect(wrapper.find('.announcement-content style').exists()).toBe(false)
  })

  it('keeps the draft in the editor when opening a link from the live preview', async () => {
    const { wrapper, modelValue } = mountEditor('[Help](docs) [Jump](#details)')
    await wrapper.get('button[aria-controls]').trigger('click')

    expect(wrapper.get('a[href="/docs"]').attributes('target')).toBe('_blank')
    expect(wrapper.get('a[href="#details"]').attributes('target')).toBeUndefined()
    expect(modelValue.value).toBe('[Help](docs) [Jump](#details)')
  })

  it('uploads a selected file and inserts Markdown at the saved selection without deleting text', async () => {
    let finish!: () => void
    post.mockImplementation(() => new Promise(resolve => {
      finish = () => resolve({ data: { url } })
    }))
    const { wrapper, modelValue } = mountEditor('Before and after')
    const textarea = wrapper.get<HTMLTextAreaElement>('textarea')
    textarea.element.setSelectionRange(7, 10)
    const picker = wrapper.get<HTMLInputElement>('input[type=file]')
    Object.defineProperty(picker.element, 'files', { value: [png] })
    await picker.trigger('change')

    expect(post).toHaveBeenCalledTimes(1)
    const [path, multipart, options] = post.mock.calls[0]
    expect(path).toBe('/admin/announcements/images')
    expect((multipart as FormData).get('file')).toBe(png)
    expect(options?.headers).toEqual({ 'Content-Type': 'multipart/form-data' })
    expect(textarea.element.readOnly).toBe(true)
    expect(wrapper.get<HTMLSelectElement>('select').element.disabled).toBe(true)
    expect(wrapper.getComponent(AnnouncementContentEditor).emitted('uploading')).toEqual([[true]])

    textarea.element.dispatchEvent(clipboardEvent([png]))
    expect(post).toHaveBeenCalledTimes(1)
    finish()
    await flushPromises()

    const expected = 'Before and![imageAlt](' + url + ')'
    expect(modelValue.value).toBe(expected + ' after')
    expect(textarea.element.selectionStart).toBe(expected.length)
    expect(textarea.element.readOnly).toBe(false)
    expect(wrapper.getComponent(AnnouncementContentEditor).emitted('uploading')).toEqual([[true], [false]])
  })

  it('pastes browser clipboard image items as HTML and leaves ordinary text paste to the browser', async () => {
    post.mockResolvedValue({ data: { url } })
    const { wrapper, modelValue } = mountEditor('<p>Before</p>', 'html')
    const textarea = wrapper.get<HTMLTextAreaElement>('textarea')
    textarea.element.setSelectionRange(9, 9)
    const text = clipboardEvent([])
    textarea.element.dispatchEvent(text)
    expect(text.defaultPrevented).toBe(false)
    expect(post).not.toHaveBeenCalled()

    const image = clipboardEvent([], [{ kind: 'file', type: 'image/png', getAsFile: () => png }])
    textarea.element.dispatchEvent(image)
    await flushPromises()
    expect(image.defaultPrevented).toBe(true)
    expect(modelValue.value).toBe('<p>Before<img src="' + url + '" alt="imageAlt"></p>')
  })

  it('rejects unsupported, oversized and multi-image inputs without changing the draft', async () => {
    const { wrapper, modelValue } = mountEditor('Draft')
    const textarea = wrapper.get('textarea')
    const svg = new File(['image'], 'notice.svg', { type: 'image/svg+xml' })
    const largePng = new File([new Uint8Array(5 * 1024 * 1024 + 1)], 'notice.png', { type: 'image/png' })

    for (const [files, error] of [[[svg], 'invalidImageType'], [[largePng], 'imageTooLarge'], [[png, png], 'tooManyImages']] as const) {
      textarea.element.dispatchEvent(clipboardEvent([...files]))
      await flushPromises()
      expect(wrapper.get('[role=alert]').text()).toBe(error)
    }

    expect(post).not.toHaveBeenCalled()
    expect(modelValue.value).toBe('Draft')
  })

  it('recovers from an upload failure and rejects unexpected image URLs', async () => {
    post.mockRejectedValueOnce({ status: 400 })
    post.mockResolvedValueOnce({ data: { url: 'https://example.test/mismatched.png' } })
    post.mockResolvedValueOnce({ data: { url } })
    const { wrapper, modelValue } = mountEditor('Draft')
    const textarea = wrapper.get('textarea')

    for (const error of ['invalidImage', 'uploadFailed']) {
      textarea.element.dispatchEvent(clipboardEvent([png]))
      await flushPromises()
      expect(wrapper.get('[role=alert]').text()).toBe(error)
      expect(modelValue.value).toBe('Draft')
    }

    textarea.element.dispatchEvent(clipboardEvent([png]))
    await flushPromises()
    expect(wrapper.find('[role=alert]').exists()).toBe(false)
    expect(modelValue.value).toContain(url)
  })

  it('preserves a new draft supplied by the parent during upload', async () => {
    let finish!: () => void
    post.mockImplementation(() => new Promise(resolve => {
      finish = () => resolve({ data: { url } })
    }))
    const { wrapper, modelValue } = mountEditor('Draft')
    wrapper.get('textarea').element.dispatchEvent(clipboardEvent([png]))
    modelValue.value = 'Replacement draft'
    await flushPromises()
    finish()
    await flushPromises()
    expect(modelValue.value).toBe('Replacement draft')
    expect(wrapper.get('[role=alert]').text()).toBe('sourceChanged')
    expect(wrapper.getComponent(AnnouncementContentEditor).emitted('uploading')).toEqual([[true], [false]])
  })

  it('aborts when unmounted and ignores an upload response after the form closes', async () => {
    let finish!: () => void
    post.mockImplementation(() => new Promise(resolve => {
      finish = () => resolve({ data: { url } })
    }))
    const { wrapper, modelValue } = mountEditor('Draft')
    const editor = wrapper.getComponent(AnnouncementContentEditor)
    wrapper.get('textarea').element.dispatchEvent(clipboardEvent([png]))
    const signal = post.mock.calls[0][2]?.signal
    wrapper.unmount()
    expect(signal?.aborted).toBe(true)
    finish()
    await flushPromises()

    expect(modelValue.value).toBe('Draft')
    expect(editor.emitted('uploading')).toEqual([[true]])
  })
})
