<template>
  <section class="card" :aria-labelledby="id + '-heading'" data-testid="custom-header-buttons">
    <div class="flex flex-wrap items-start justify-between gap-4 border-b border-gray-100 px-4 py-4 dark:border-dark-700 sm:px-6">
      <div class="min-w-0">
        <h2 :id="id + '-heading'" class="text-lg font-semibold text-gray-900 dark:text-white">
          {{ t(prefix + 'title') }}
        </h2>
        <p class="mt-1 text-sm text-gray-500 dark:text-gray-400">{{ t(prefix + 'description') }}</p>
      </div>
      <button
        ref="addButton"
        type="button"
        class="btn btn-secondary min-h-11"
        aria-haspopup="dialog"
        :disabled="disabled || buttons.length >= limits.count"
        :aria-describedby="buttons.length >= limits.count ? id + '-limit' : undefined"
        data-testid="add-header-button"
        @click="openEditor()"
      >
        <Icon name="plus" size="sm" aria-hidden="true" />
        {{ t(prefix + 'add') }}
      </button>
    </div>

    <p v-if="!buttons.length" class="px-4 py-5 text-sm text-gray-500 dark:text-gray-400 sm:px-6">
      {{ t(prefix + 'empty') }}
    </p>
    <ol v-else ref="list" class="divide-y divide-gray-100 px-4 dark:divide-dark-700 sm:px-6" role="list">
      <li
        v-for="(button, index) in buttons"
        :key="button.id"
        class="flex flex-wrap items-center justify-between gap-x-4 gap-y-1 py-3"
        data-testid="header-button-row"
      >
        <div class="min-w-0 flex-1 basis-full sm:basis-0">
          <div class="flex min-w-0 items-center gap-2 font-medium text-gray-900 dark:text-white">
            <HeaderButtonIcon :icon="button.icon" :icon-url="button.icon_url" />
            <span class="min-w-0 [overflow-wrap:anywhere]">{{ button.text }}</span>
          </div>
          <p class="mt-0.5 truncate text-xs text-gray-500 dark:text-gray-400" :title="button.action === 'link' ? button.url : button.title">
            {{ t(prefix + button.action) }} · {{ button.action === 'link' ? button.url : button.title }}
          </p>
        </div>
        <div class="flex items-center">
          <button
            type="button"
            class="btn btn-ghost min-h-11 min-w-11 justify-center px-2"
            :aria-label="t(prefix + 'moveUp', { name: button.text })"
            :title="t(prefix + 'moveUp', { name: button.text })"
            :disabled="disabled || index === 0"
            data-header-action="up"
            @click="moveButton(index, -1)"
          >
            <Icon name="chevronUp" size="sm" aria-hidden="true" />
          </button>
          <button
            type="button"
            class="btn btn-ghost min-h-11 min-w-11 justify-center px-2"
            :aria-label="t(prefix + 'moveDown', { name: button.text })"
            :title="t(prefix + 'moveDown', { name: button.text })"
            :disabled="disabled || index === buttons.length - 1"
            data-header-action="down"
            @click="moveButton(index, 1)"
          >
            <Icon name="chevronDown" size="sm" aria-hidden="true" />
          </button>
          <button
            type="button"
            class="btn btn-ghost min-h-11 min-w-11 justify-center px-2"
            :aria-label="t(prefix + 'editNamed', { name: button.text })"
            :title="t(prefix + 'editNamed', { name: button.text })"
            aria-haspopup="dialog"
            :disabled="disabled"
            data-header-action="edit"
            @click="openEditor(button)"
          >
            <Icon name="edit" size="sm" aria-hidden="true" />
          </button>
          <button
            type="button"
            class="btn btn-ghost min-h-11 min-w-11 justify-center px-2 text-red-600 dark:text-red-400"
            :aria-label="t(prefix + 'removeNamed', { name: button.text })"
            :title="t(prefix + 'removeNamed', { name: button.text })"
            :disabled="disabled"
            data-header-action="remove"
            @click="removeButton(index)"
          >
            <Icon name="trash" size="sm" aria-hidden="true" />
          </button>
        </div>
      </li>
    </ol>
    <p v-if="buttons.length >= limits.count" :id="id + '-limit'" class="px-4 pb-4 text-sm text-gray-500 dark:text-gray-400 sm:px-6">
      {{ t(prefix + 'limit', { count: limits.count }) }}
    </p>
    <p class="sr-only" role="status">{{ status }}</p>

    <BaseDialog
      v-if="draft"
      show
      :title="t(prefix + (draft.id ? 'edit' : 'add'))"
      :width="draft.action === 'dialog' ? 'wide' : 'normal'"
      :show-close-button="!uploading"
      :close-on-escape="!uploading"
      @close="closeEditor"
    >
      <form :id="id + '-form'" class="space-y-4" novalidate @submit.stop.prevent="applyEditor">
        <div>
          <label class="input-label" :for="id + '-text'">{{ t(prefix + 'text') }}</label>
          <input
            :id="id + '-text'"
            v-model="draft.text"
            type="text"
            class="input"
            :aria-invalid="errors.text ? 'true' : undefined"
            :aria-describedby="errors.text ? id + '-text-error' : undefined"
            required
            data-testid="header-button-text"
          />
          <p v-if="errors.text" :id="id + '-text-error'" class="mt-1 text-sm text-red-600 dark:text-red-400" role="alert">{{ errors.text }}</p>
        </div>
        <div class="grid gap-4 sm:grid-cols-2">
          <div>
            <label class="input-label" :for="id + '-icon'">{{ t(prefix + 'icon') }}</label>
            <select
              :id="id + '-icon'"
              v-model="draft.icon"
              class="input"
              :disabled="disabled || uploading || !!draft.icon_url"
              :aria-describedby="draft.icon_url ? id + '-icon-active' : undefined"
              data-testid="header-button-icon"
            >
              <option value="">{{ t(prefix + 'noIcon') }}</option>
              <option value="qq">QQ</option>
              <option value="wechat">{{ t(prefix + 'wechat') }}</option>
              <option value="telegram">Telegram</option>
            </select>
          </div>
          <div>
            <label class="input-label" :for="id + '-action'">{{ t(prefix + 'action') }}</label>
            <select :id="id + '-action'" v-model="draft.action" class="input" :disabled="uploading" data-testid="header-button-action">
              <option value="link">{{ t(prefix + 'link') }}</option>
              <option value="dialog">{{ t(prefix + 'dialog') }}</option>
            </select>
          </div>
        </div>
        <div class="space-y-2">
          <div class="flex flex-wrap items-center gap-2">
            <input
              ref="iconFilePicker"
              type="file"
              :accept="announcementImageTypes.join(',')"
              :aria-label="t(prefix + 'uploadIcon')"
              :disabled="disabled || uploading"
              data-testid="header-button-icon-file"
              hidden
              @change="onIconFileSelected"
            />
            <button
              ref="iconUploadButton"
              type="button"
              class="btn btn-secondary min-h-11"
              :disabled="disabled || uploading"
              :aria-describedby="id + '-icon-hint' + (iconUploadError ? ' ' + id + '-icon-error' : '')"
              data-testid="upload-header-button-icon"
              @click="iconFilePicker?.click()"
            >
              {{ t(prefix + (draft.icon_url ? 'replaceIcon' : 'uploadIcon')) }}
            </button>
            <button
              v-if="draft.icon_url"
              type="button"
              class="btn btn-ghost min-h-11"
              :disabled="disabled || uploading"
              data-testid="remove-header-button-icon"
              @click="removeCustomIcon"
            >
              {{ t(prefix + (draft.icon ? 'restoreBuiltInIcon' : 'removeIcon')) }}
            </button>
            <div v-if="draft.icon || draft.icon_url" class="flex items-center gap-2 px-2 text-sm text-gray-600 dark:text-gray-300" data-testid="header-button-icon-preview">
              <HeaderButtonIcon :icon="draft.icon" :icon-url="draft.icon_url" />
              <span>{{ t(prefix + 'iconPreview') }}</span>
            </div>
          </div>
          <p :id="id + '-icon-hint'" class="input-hint">{{ t(prefix + 'iconHint', { size: maxAnnouncementImageSizeMiB }) }}</p>
          <p v-if="draft.icon_url" :id="id + '-icon-active'" class="sr-only">{{ t(prefix + 'customIconActive') }}</p>
          <p v-if="iconUploadError" :id="id + '-icon-error'" class="text-sm text-red-700 dark:text-red-400" role="alert">
            {{ t('admin.announcements.contentEditor.' + iconUploadError, { size: maxAnnouncementImageSizeMiB }) }}
          </p>
        </div>
        <div v-if="draft.action === 'link'">
          <label class="input-label" :for="id + '-url'">{{ t(prefix + 'url') }}</label>
          <input
            :id="id + '-url'"
            v-model="draft.url"
            type="text"
            inputmode="url"
            autocapitalize="off"
            spellcheck="false"
            class="input"
            :aria-invalid="errors.url ? 'true' : undefined"
            :aria-describedby="id + (errors.url ? '-url-error' : '-url-hint')"
            required
            data-testid="header-button-url"
          />
          <p v-if="errors.url" :id="id + '-url-error'" class="mt-1 text-sm text-red-600 dark:text-red-400" role="alert">{{ errors.url }}</p>
          <p v-else :id="id + '-url-hint'" class="mt-1 text-xs text-gray-500 dark:text-gray-400">{{ t(prefix + 'urlHint') }}</p>
        </div>
        <template v-else>
          <div>
            <label class="input-label" :for="id + '-title'">{{ t(prefix + 'dialogTitle') }}</label>
            <input
              :id="id + '-title'"
              v-model="draft.title"
              type="text"
              class="input"
              :aria-invalid="errors.title ? 'true' : undefined"
              :aria-describedby="errors.title ? id + '-title-error' : undefined"
              required
              data-testid="header-button-title"
            />
            <p v-if="errors.title" :id="id + '-title-error'" class="mt-1 text-sm text-red-600 dark:text-red-400" role="alert">{{ errors.title }}</p>
          </div>
          <div
            :id="id + '-content'"
            :aria-label="t(prefix + 'content')"
            :aria-describedby="errors.content ? id + '-content-error' : undefined"
            tabindex="-1"
            role="group"
          >
            <AnnouncementContentEditor
              v-model="draft.content"
              v-model:format="draft.content_format"
              :disabled="disabled || iconUploading"
              required
              @uploading="contentImageUploading = $event"
            />
            <p v-if="errors.content" :id="id + '-content-error'" class="mt-1 text-sm text-red-600 dark:text-red-400" role="alert">{{ errors.content }}</p>
          </div>
        </template>
      </form>
      <template #footer>
        <p v-if="uploading" class="mr-auto text-sm text-gray-500 dark:text-gray-400" role="status">{{ t(prefix + 'uploading') }}</p>
        <button type="button" class="btn btn-secondary" :disabled="uploading" data-testid="cancel-header-button" @click="closeEditor">
          {{ t('common.cancel') }}
        </button>
        <button type="submit" :form="id + '-form'" class="btn btn-primary" :disabled="disabled || uploading" data-testid="apply-header-button">
          {{ t(prefix + (draft.id ? 'apply' : 'add')) }}
        </button>
      </template>
    </BaseDialog>
  </section>
</template>

<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, ref, useId } from 'vue'
import { useI18n } from 'vue-i18n'
import { uploadAnnouncementImage } from '@/api/admin/announcementImages'
import AnnouncementContentEditor from '@/components/admin/announcements/AnnouncementContentEditor.vue'
import BaseDialog from '@/components/common/BaseDialog.vue'
import HeaderButtonIcon from '@/components/common/HeaderButtonIcon.vue'
import Icon from '@/components/icons/Icon.vue'
import type { CustomHeaderButton } from '@/types'
import {
  announcementImageTypes,
  announcementImageUploadError,
  maxAnnouncementImageSizeMiB,
  validateAnnouncementImage,
} from '@/utils/announcementImage'
import { sanitizeHeaderButtonUrl } from '@/utils/headerButtonUrl'

const props = defineProps<{ disabled?: boolean }>()
const emit = defineEmits<{ editing: [open: boolean] }>()
const buttons = defineModel<CustomHeaderButton[]>({ required: true })
const { t } = useI18n()
const prefix = 'admin.settings.features.headerButtons.'
const id = useId()
const limits = { count: 20, text: 40, title: 200, url: 2048, content: 32 * 1024 }
const encoder = new TextEncoder()
const draft = ref<CustomHeaderButton | null>(null)
const attempted = ref(false)
const contentImageUploading = ref(false)
const iconUploading = ref(false)
const uploading = computed(() => contentImageUploading.value || iconUploading.value)
const iconUploadError = ref('')
const iconFilePicker = ref<HTMLInputElement>()
const iconUploadButton = ref<HTMLButtonElement>()
const status = ref('')
const addButton = ref<HTMLButtonElement | null>(null)
const list = ref<HTMLOListElement | null>(null)
let iconUploadController: AbortController | undefined

onBeforeUnmount(() => iconUploadController?.abort())

const errors = computed(() => {
  const value = draft.value
  const result: Partial<Record<'text' | 'url' | 'title' | 'content', string>> = {}
  if (!value || !attempted.value) return result

  const text = value.text.trim()
  if (!text) result.text = t(prefix + 'textRequired')
  else if (Array.from(text).length > limits.text) result.text = t(prefix + 'textTooLong', { count: limits.text })

  if (value.action === 'link') {
    const url = sanitizeHeaderButtonUrl(value.url)
    if (!url) result.url = t(prefix + 'urlInvalid')
    else if (encoder.encode(url).length > limits.url) result.url = t(prefix + 'urlTooLong', { count: limits.url })
  } else {
    const title = value.title.trim()
    if (!title) result.title = t(prefix + 'titleRequired')
    else if (Array.from(title).length > limits.title) result.title = t(prefix + 'titleTooLong', { count: limits.title })

    if (!value.content.trim()) result.content = t(prefix + 'contentRequired')
    else if (encoder.encode(value.content).length > limits.content) result.content = t(prefix + 'contentTooLong', { count: limits.content / 1024 })
  }
  return result
})

function openEditor(button?: CustomHeaderButton) {
  if (props.disabled || (!button && buttons.value.length >= limits.count)) return

  attempted.value = false
  iconUploadError.value = ''
  draft.value = button ? { ...button } : {
    id: '', text: '', icon: '', action: 'link', url: '', title: '', content: '', content_format: 'markdown',
  }
  emit('editing', true)
}

async function onIconFileSelected(event: Event) {
  const input = event.target as HTMLInputElement
  const file = input.files?.[0]
  input.value = ''
  const value = draft.value
  if (!file || !value || props.disabled || uploading.value) return

  iconUploadError.value = validateAnnouncementImage(file)
  if (iconUploadError.value) return

  const controller = new AbortController()
  iconUploadController = controller
  iconUploading.value = true
  try {
    const url = await uploadAnnouncementImage(file, controller.signal)
    if (!controller.signal.aborted) value.icon_url = url
  } catch (error) {
    if (!controller.signal.aborted) iconUploadError.value = announcementImageUploadError(error)
  } finally {
    if (!controller.signal.aborted) {
      iconUploadController = undefined
      iconUploading.value = false
      await nextTick()
      if (document.activeElement === document.body) iconUploadButton.value?.focus()
    }
  }
}

async function removeCustomIcon() {
  if (!draft.value || props.disabled || uploading.value) return

  delete draft.value.icon_url
  iconUploadError.value = ''
  await nextTick()
  document.getElementById(id + '-icon')?.focus()
}

function closeEditor() {
  if (uploading.value) return

  draft.value = null
  emit('editing', false)
}

async function applyEditor() {
  const value = draft.value
  if (!value || props.disabled || uploading.value) return

  attempted.value = true
  const invalid = Object.keys(errors.value)[0]
  if (invalid) {
    await nextTick()
    document.getElementById(id + '-' + invalid)?.focus()
    return
  }

  const isLink = value.action === 'link'
  const cleaned: CustomHeaderButton = {
    id: value.id || (globalThis.crypto?.randomUUID?.() ?? [Date.now(), Math.random().toString(36).slice(2)].join('-')),
    text: value.text.trim(),
    icon: value.icon,
    ...(value.icon_url ? { icon_url: value.icon_url } : {}),
    action: value.action,
    url: isLink ? value.url.trim() : '',
    title: isLink ? '' : value.title.trim(),
    content: isLink ? '' : value.content,
    content_format: isLink ? 'markdown' : value.content_format,
  }
  buttons.value = value.id
    ? buttons.value.map((button) => button.id === value.id ? cleaned : button)
    : [...buttons.value, cleaned]
  closeEditor()
  if (!value.id) {
    await nextTick()
    if (buttons.value.length === limits.count) focusRowButton(limits.count - 1, 'edit')
  }
}

function focusRowButton(index: number, action: string) {
  const row = list.value?.children[index]
  const preferred = row?.querySelector<HTMLButtonElement>('[data-header-action="' + action + '"]:enabled')
  const target = preferred ?? row?.querySelector<HTMLButtonElement>('[data-header-action="edit"]:enabled') ?? addButton.value
  target?.focus()
}

async function moveButton(index: number, offset: -1 | 1) {
  const next = index + offset
  if (props.disabled || next < 0 || next >= buttons.value.length) return

  const reordered = [...buttons.value]
  const [button] = reordered.splice(index, 1)
  reordered.splice(next, 0, button)
  buttons.value = reordered
  status.value = t(prefix + 'moved', { name: button.text, position: next + 1 })
  await nextTick()
  focusRowButton(next, offset === -1 ? 'up' : 'down')
}

async function removeButton(index: number) {
  if (props.disabled) return

  const button = buttons.value[index]
  buttons.value = buttons.value.filter((_, position) => index !== position)
  status.value = t(prefix + 'removed', { name: button.text })
  await nextTick()
  focusRowButton(Math.min(index, buttons.value.length - 1), 'remove')
}
</script>
