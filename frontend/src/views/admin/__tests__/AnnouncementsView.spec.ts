import { enableAutoUnmount, flushPromises, mount } from '@vue/test-utils'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import AnnouncementsView from '../AnnouncementsView.vue'
import AnnouncementContentEditor from '@/components/admin/announcements/AnnouncementContentEditor.vue'
import type { Announcement } from '@/types'

const { list, create, update, getById, getGroups, copyToClipboard, showError, showSuccess } = vi.hoisted(() => ({
  list: vi.fn(),
  create: vi.fn(),
  update: vi.fn(),
  getById: vi.fn(),
  getGroups: vi.fn(),
  copyToClipboard: vi.fn(),
  showError: vi.fn(),
  showSuccess: vi.fn(),
}))

vi.mock('@/api/admin', () => ({ adminAPI: { announcements: { list, create, update, getById }, groups: { getAll: getGroups } } }))
vi.mock('@/components/layout/AppLayout.vue', () => ({ default: { template: '<div><slot /></div>' } }))
vi.mock('@/composables/useClipboard', () => ({ useClipboard: () => ({ copyToClipboard }) }))
vi.mock('@/stores/app', () => ({ useAppStore: () => ({ showError, showSuccess }) }))
vi.mock('vue-i18n', async (importOriginal) => ({
  ...(await importOriginal<typeof import('vue-i18n')>()),
  useI18n: () => ({ t: (key: string) => key }),
}))

const legacyAnnouncement: Announcement = {
  id: 1,
  title: 'Legacy announcement',
  content: '## Original text',
  status: 'draft',
  notify_mode: 'silent',
  targeting: { any_of: [] },
  created_at: '2026-12-28T08:00:00Z',
  updated_at: '2026-12-28T08:00:00.123456789Z',
}

function renderView() {
  return mount(AnnouncementsView, {
    global: {
      stubs: {
        TablePageLayout: { template: '<div><slot name="filters" /><slot name="table" /></div>' },
        ConsolePrimaryAction: { template: '<div><slot /></div>' },
        DataTable: {
          props: ['data'],
          inheritAttrs: false,
          template: `
            <div v-for="row in data" :key="row.id">
              <slot name="cell-title" :row="row" :value="row.title" />
              <slot name="cell-actions" :row="row" />
            </div>
          `,
        },
        BaseDialog: { props: ['show'], template: '<div v-if="show"><slot /><slot name="footer" /></div>' },
        AnnouncementContentEditor: true,
        AnnouncementTargetingEditor: true,
        AnnouncementReadStatusDialog: true,
        AnnouncementPopup: true,
        ConfirmDialog: true,
        Select: true,
        Icon: true,
      },
    },
  })
}

enableAutoUnmount(afterEach)

describe('AnnouncementsView content format', () => {
  beforeEach(() => {
    vi.resetAllMocks()
    list.mockResolvedValue({ items: [legacyAnnouncement], page: 1, page_size: 20, total: 1, pages: 1 })
    getGroups.mockResolvedValue([])
    create.mockResolvedValue({})
    update.mockResolvedValue({})
  })

  it('defaults new announcements to Markdown and blocks both save paths during upload', async () => {
    const wrapper = renderView()
    await wrapper.get('button.btn-primary').trigger('click')
    await wrapper.get('#announcement-title').setValue('Welcome')

    const editor = wrapper.getComponent(AnnouncementContentEditor)
    expect(editor.props('format')).toBe('markdown')
    editor.vm.$emit('update:format', 'html')
    editor.vm.$emit('update:modelValue', '<p>Welcome</p>')
    editor.vm.$emit('uploading', true)
    await wrapper.get('form').trigger('submit')
    expect(create).not.toHaveBeenCalled()
    expect(wrapper.get('button[form="announcement-form"]').attributes('disabled')).toBeDefined()

    const content = '<p><img src="/announcement-images/example.png" alt="Welcome"></p>'
    editor.vm.$emit('update:modelValue', content)
    editor.vm.$emit('uploading', false)
    await wrapper.vm.$nextTick()
    expect(wrapper.get('button[form="announcement-form"]').attributes('disabled')).toBeUndefined()
    await wrapper.get('form').trigger('submit')
    expect(create).toHaveBeenCalledWith(expect.objectContaining({ title: 'Welcome', content, content_format: 'html' }))
    expect(create.mock.calls[0][0]).not.toHaveProperty('expected_updated_at')
  })

  it('does not send a format change when editing an older announcement', async () => {
    const wrapper = renderView()
    await flushPromises()
    expect(wrapper.text()).toContain('Original text')
    expect(wrapper.text()).not.toContain('## Original text')
    await wrapper.get('button[title="common.edit"]').trigger('click')

    expect(wrapper.getComponent(AnnouncementContentEditor).props('format')).toBe('markdown')
    await wrapper.get('#announcement-title').setValue('Updated title')
    await wrapper.get('form').trigger('submit')
    expect(update).toHaveBeenCalledWith(legacyAnnouncement.id, {
      expected_updated_at: legacyAnnouncement.updated_at,
      title: 'Updated title',
    })
  })

  it('loads the saved format and sends format-only edits', async () => {
    list.mockResolvedValue({ items: [{ ...legacyAnnouncement, content_format: 'html' }], page: 1, page_size: 20, total: 1, pages: 1 })
    const wrapper = renderView()
    await flushPromises()
    await wrapper.get('button[title="common.edit"]').trigger('click')

    const editor = wrapper.getComponent(AnnouncementContentEditor)
    expect(editor.props('format')).toBe('html')
    editor.vm.$emit('update:format', 'markdown')
    await wrapper.get('form').trigger('submit')
    expect(update).toHaveBeenCalledWith(legacyAnnouncement.id, {
      expected_updated_at: legacyAnnouncement.updated_at,
      content_format: 'markdown',
    })
  })

  it('opens a fresh form after canceling an upload', async () => {
    const wrapper = renderView()
    await wrapper.get('button.btn-primary').trigger('click')
    wrapper.getComponent(AnnouncementContentEditor).vm.$emit('uploading', true)
    await wrapper.get('button[type="button"].btn-secondary').trigger('click')

    await wrapper.get('button.btn-primary').trigger('click')
    expect(wrapper.getComponent(AnnouncementContentEditor).props('modelValue')).toBe('')
    expect(wrapper.get('button[form="announcement-form"]').attributes('disabled')).toBeUndefined()
  })

  it('preserves and copies the draft when a concurrent edit requires a reload', async () => {
    update.mockRejectedValueOnce({ status: 409, reason: 'ANNOUNCEMENT_CONFLICT' })
    const latest = {
      ...legacyAnnouncement,
      title: 'Online title',
      content: '<p>Online content</p>',
      content_format: 'html',
      updated_at: '2026-12-28T08:00:00.123456790Z',
    }
    getById.mockRejectedValueOnce(new Error('offline')).mockResolvedValueOnce(latest)
    const wrapper = renderView()
    await flushPromises()
    await wrapper.get('button[title="common.edit"]').trigger('click')

    const titleInput = wrapper.get<HTMLInputElement>('#announcement-title')
    const editor = wrapper.getComponent(AnnouncementContentEditor)
    const action = (key: string) => wrapper.findAll('button').find(button => button.text() === key)!
    await titleInput.setValue('Draft title')
    editor.vm.$emit('update:modelValue', '**Draft body**')
    await wrapper.get('form').trigger('submit')
    await flushPromises()

    expect(wrapper.get('[role="status"]').text()).toBe('admin.announcements.conflict.message')
    expect(titleInput.element.value).toBe('Draft title')
    expect(editor.props('modelValue')).toBe('**Draft body**')
    expect(wrapper.get('button[form="announcement-form"]').attributes('disabled')).toBeDefined()
    await wrapper.get('form').trigger('submit')
    expect(update).toHaveBeenCalledTimes(1)

    await action('admin.announcements.conflict.copyDraft').trigger('click')
    expect(copyToClipboard).toHaveBeenCalledWith('Draft title\n\n**Draft body**')
    await action('admin.announcements.conflict.reload').trigger('click')
    await flushPromises()
    expect(showError).toHaveBeenCalledWith('admin.announcements.conflict.reloadFailed')
    expect(titleInput.element.value).toBe('Draft title')
    expect(editor.props('modelValue')).toBe('**Draft body**')

    await action('admin.announcements.conflict.reload').trigger('click')
    await flushPromises()
    expect(getById).toHaveBeenCalledWith(legacyAnnouncement.id)
    expect(wrapper.get('[role="status"]').text()).toBe('admin.announcements.conflict.reloaded')
    expect(titleInput.element.value).toBe(latest.title)
    expect(editor.props('modelValue')).toBe(latest.content)
    expect(editor.props('format')).toBe(latest.content_format)
    await action('admin.announcements.conflict.copyDraft').trigger('click')
    expect(copyToClipboard).toHaveBeenLastCalledWith('Draft title\n\n**Draft body**')

    await titleInput.setValue('Merged title')
    await wrapper.get('form').trigger('submit')
    expect(update).toHaveBeenLastCalledWith(legacyAnnouncement.id, {
      expected_updated_at: latest.updated_at,
      title: 'Merged title',
    })
  })
})
