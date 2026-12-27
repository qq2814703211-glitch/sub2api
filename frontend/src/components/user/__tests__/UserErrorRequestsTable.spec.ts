import { flushPromises, mount } from '@vue/test-utils'
import { expect, it, vi } from 'vitest'
import UserErrorRequestsTable from '../UserErrorRequestsTable.vue'
import en from '@/i18n/locales/en/dashboard'

const { getMyErrorDetail } = vi.hoisted(() => ({ getMyErrorDetail: vi.fn() }))
vi.mock('@/api/usage', () => ({ getMyErrorDetail }))

vi.mock('vue-i18n', async (importOriginal) => {
  const actual = await importOriginal<typeof import('vue-i18n')>()
  return {
    ...actual,
    useI18n: () => ({
      t: (key: string) => key === 'usage.errors.categories.usage_incomplete'
        ? en.usage.errors.categories.usage_incomplete
        : key,
    }),
  }
})

it('shows incomplete usage and HTTP 403 separately on mobile and opens the incomplete detail', async () => {
  const matchMedia = window.matchMedia
  const viewport = vi.spyOn(window, 'matchMedia').mockImplementation((query) => ({
    ...matchMedia(query),
    matches: false,
  }))
  const incomplete = {
    id: -12,
    created_at: '2026-08-19T00:00:00Z',
    model: 'grok-4.7',
    inbound_endpoint: '/v1/responses',
    status_code: 0,
    category: 'usage_incomplete',
    platform: 'grok',
    message: '',
    key_name: 'demo',
    key_deleted: false,
  }
  const refused = { ...incomplete, id: 7, status_code: 403, category: 'invalid_request', message: 'Request refused' }
  getMyErrorDetail.mockResolvedValue({ ...incomplete, error_body: '' })

  const wrapper = mount(UserErrorRequestsTable, {
    props: { rows: [incomplete, refused], total: 2, loading: false, page: 1, pageSize: 20 },
    global: { stubs: {
      BaseDialog: { props: ['show'], template: '<div v-if="show" role="dialog"><slot /></div>' },
      IpGeoCell: true,
      IpGeoBatchToolbar: true,
      Pagination: true,
    } },
  })

  try {
    const statuses = wrapper.findAll('.table-cards [data-field="status"] button')
    expect(statuses).toHaveLength(2)
    expect(statuses[0].text()).toMatch(/—$/)
    expect(statuses[1].text()).toMatch(/403$/)
    expect(wrapper.text()).toContain('Incomplete usage')
    expect(wrapper.text()).toContain('Request refused')

    await statuses[0].trigger('click')
    await flushPromises()
    expect(getMyErrorDetail).toHaveBeenCalledWith(-12)
    const dialog = wrapper.get('[role="dialog"]')
    expect(dialog.text()).toContain('Incomplete usage')
    expect(dialog.text()).toMatch(/usage\.errors\.status\s*—/)
  } finally {
    wrapper.unmount()
    viewport.mockRestore()
  }
})
