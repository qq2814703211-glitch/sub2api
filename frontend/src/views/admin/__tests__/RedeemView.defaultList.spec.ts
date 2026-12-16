import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'

import RedeemView from '../RedeemView.vue'

const { listRedeemCodes, getAllGroups, showSuccess, showError, showInfo } = vi.hoisted(() => ({
  listRedeemCodes: vi.fn(),
  getAllGroups: vi.fn(),
  showSuccess: vi.fn(),
  showError: vi.fn(),
  showInfo: vi.fn(),
}))

vi.mock('@/api/admin', () => ({
  adminAPI: {
    redeem: {
      list: listRedeemCodes,
      generate: vi.fn(),
      delete: vi.fn(),
      batchDelete: vi.fn(),
      batchUpdate: vi.fn(),
      exportCodes: vi.fn(),
    },
    groups: {
      getAll: getAllGroups,
    },
  },
}))

vi.mock('@/stores/app', () => ({
  useAppStore: () => ({ showSuccess, showError, showInfo }),
}))

vi.mock('@/composables/useClipboard', () => ({
  useClipboard: () => ({ copyToClipboard: vi.fn() }),
}))

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({ t: (key: string) => key }),
  }
})

const DataTableStub = {
  name: 'DataTable',
  props: ['columns', 'data', 'loading', 'serverSideSort', 'defaultSortKey', 'defaultSortOrder'],
  emits: ['sort'],
  template: '<div data-testid="data-table" />',
}

const SelectStub = {
  name: 'Select',
  props: ['modelValue', 'options'],
  emits: ['update:modelValue', 'change'],
  setup(
    props: { modelValue: unknown; options: Array<{ value: unknown; label: string }> },
    { emit }: { emit: (event: string, ...args: unknown[]) => void },
  ) {
    const onChange = (event: Event) => {
      const raw = (event.target as HTMLSelectElement).value
      const option = props.options.find(item => String(item.value ?? '') === raw)
      const value = option ? option.value : raw
      emit('update:modelValue', value)
      emit('change', value, option ?? null)
    }
    return { onChange }
  },
  template: `
    <select :value="modelValue ?? ''" @change="onChange">
      <option v-for="option in options" :key="String(option.value ?? '')" :value="option.value ?? ''">
        {{ option.label }}
      </option>
    </select>
  `,
}

const PaginationStub = {
  name: 'Pagination',
  props: ['page', 'total', 'pageSize'],
  emits: ['update:page', 'update:pageSize'],
  template: '<button data-test="goto-page-2" @click="$emit(\'update:page\', 2)">page 2</button>',
}

function response() {
  return {
    items: [
      {
        id: 1,
        code: 'USED-1',
        type: 'balance',
        value: 10,
        status: 'used',
        used_by: 1,
        used_at: '2026-12-14T08:00:00Z',
        created_at: '2026-12-01T00:00:00Z',
        expires_at: null,
      },
      {
        id: 2,
        code: 'UNUSED-2',
        type: 'balance',
        value: 20,
        status: 'unused',
        used_by: null,
        used_at: null,
        created_at: '2026-12-01T00:00:00Z',
        expires_at: null,
      },
    ],
    total: 42,
    page: 1,
    page_size: 20,
    pages: 3,
  }
}

function mountView() {
  return mount(RedeemView, {
    attachTo: document.body,
    global: {
      stubs: {
        AppLayout: { template: '<div><slot /></div>' },
        TablePageLayout: {
          template: '<div><slot name="filters" /><slot name="table" /><slot name="pagination" /></div>',
        },
        DataTable: DataTableStub,
        Pagination: PaginationStub,
        ConfirmDialog: true,
        Select: SelectStub,
        GroupBadge: true,
        GroupOptionItem: true,
        Icon: true,
        Teleport: true,
      },
    },
  })
}

function lastFilters(): Record<string, unknown> {
  const call = listRedeemCodes.mock.calls.at(-1)!
  return call[2] as Record<string, unknown>
}

function lastPage(): number {
  return listRedeemCodes.mock.calls.at(-1)![0] as number
}

describe('admin RedeemView default listing', () => {
  beforeEach(() => {
    localStorage.clear()
    document.body.innerHTML = ''
    for (const fn of [listRedeemCodes, getAllGroups, showSuccess, showError, showInfo]) fn.mockReset()
    listRedeemCodes.mockResolvedValue(response())
    getAllGroups.mockResolvedValue([])
  })

  it('requests all statuses sorted by used_at desc on first load', async () => {
    const wrapper = mountView()
    await flushPromises()

    expect(listRedeemCodes).toHaveBeenCalledTimes(1)
    expect(lastPage()).toBe(1)
    expect(lastFilters()).toEqual({
      type: undefined,
      status: undefined,
      search: undefined,
      sort_by: 'used_at',
      sort_order: 'desc',
    })

    const selects = wrapper.findAllComponents(SelectStub)
    expect(selects[0].props('modelValue')).toBe('')
    expect(selects[1].props('modelValue')).toBe('')
    expect(selects[1].props('options')[0]).toEqual({ value: '', label: 'admin.redeem.allStatus' })

    const table = wrapper.findComponent(DataTableStub)
    expect(table.props('serverSideSort')).toBe(true)
    expect(table.props('defaultSortKey')).toBe('used_at')
    expect(table.props('defaultSortOrder')).toBe('desc')
    wrapper.unmount()
  })

  it('resets to page 1 when a filter changes or is cleared, keeping the default sort', async () => {
    const wrapper = mountView()
    await flushPromises()

    // 先切到第 2 页，再选状态筛选：必须回到第 1 页且状态进入查询。
    await wrapper.get('[data-test="goto-page-2"]').trigger('click')
    await flushPromises()
    expect(lastPage()).toBe(2)

    const statusSelect = wrapper.findAllComponents(SelectStub)[1]
    await statusSelect.get('select').setValue('used')
    await flushPromises()
    expect(lastPage()).toBe(1)
    expect(lastFilters()).toMatchObject({
      type: undefined,
      status: 'used',
      search: undefined,
      sort_by: 'used_at',
      sort_order: 'desc',
    })

    // 清筛（回到「全部状态」）也重新加载第 1 页，排序仍是 used_at desc。
    await statusSelect.get('select').setValue('')
    await flushPromises()
    expect(lastPage()).toBe(1)
    expect(lastFilters()).toMatchObject({
      type: undefined,
      status: undefined,
      search: undefined,
      sort_by: 'used_at',
      sort_order: 'desc',
    })
    wrapper.unmount()
  })

  it('sends explicit sort changes and resets to page 1', async () => {
    const wrapper = mountView()
    await flushPromises()
    await wrapper.get('[data-test="goto-page-2"]').trigger('click')
    await flushPromises()
    expect(lastPage()).toBe(2)

    const table = wrapper.findComponent(DataTableStub)
    table.vm.$emit('sort', 'value', 'asc')
    await flushPromises()
    expect(lastPage()).toBe(1)
    expect(lastFilters()).toMatchObject({ sort_by: 'value', sort_order: 'asc' })

    table.vm.$emit('sort', 'used_at', 'desc')
    await flushPromises()
    expect(lastFilters()).toMatchObject({ sort_by: 'used_at', sort_order: 'desc' })
    wrapper.unmount()
  })
})
