<template>
  <div class="announcement-editor space-y-2">
    <div class="flex flex-wrap items-end justify-between gap-x-4 gap-y-2">
      <div>
        <label class="input-label" :for="formatId">{{ copy('format') }}</label>
        <select :id="formatId" v-model="format" class="input" :disabled="locked">
          <option value="markdown">{{ copy('markdown') }}</option>
          <option value="html">{{ copy('html') }}</option>
        </select>
      </div>
      <div class="flex flex-wrap gap-2">
        <input
          ref="filePicker"
          type="file"
          :accept="imageTypes.join(',')"
          :aria-label="copy('insertImage')"
          :disabled="locked"
          hidden
          @change="onFileSelected"
        />
        <button
          ref="imageButton"
          type="button"
          class="btn btn-secondary btn-sm"
          :disabled="locked"
          :aria-describedby="imageHintId"
          @click="filePicker?.click()"
        >
          {{ copy(uploading ? 'uploading' : 'insertImage') }}
        </button>
        <button
          type="button"
          class="btn btn-secondary btn-sm"
          :aria-expanded="previewVisible"
          :aria-controls="previewId"
          @click="previewVisible = !previewVisible"
        >
          {{ copy(previewVisible ? 'hidePreview' : 'preview') }}
        </button>
      </div>
    </div>

    <div>
      <label class="input-label" :for="editorId">{{ copy('label') }}</label>
      <textarea
        :id="editorId"
        ref="editor"
        v-model="source"
        spellcheck="false"
        rows="6"
        class="input resize-y font-mono"
        :disabled="disabled"
        :readonly="uploading"
        :required="required"
        :aria-busy="uploading"
        :aria-describedby="uploadError ? imageHintId + ' ' + uploadErrorId : imageHintId"
        @paste="onPaste"
      ></textarea>
      <p :id="imageHintId" class="input-hint">{{ copy('imageHint', { size: maxImageSizeMiB }) }}</p>
      <p v-if="uploading" class="sr-only" role="status">{{ copy('uploading') }}</p>
      <p v-if="uploadError" :id="uploadErrorId" class="text-sm text-red-700 dark:text-red-400" role="alert">
        {{ copy(uploadError, { size: maxImageSizeMiB }) }}
      </p>
    </div>

    <div
      v-show="previewVisible"
      :id="previewId"
      class="min-w-0 border-t border-gray-200 pt-3 dark:border-dark-600"
      role="region"
      :aria-label="copy('preview')"
    >
      <template v-if="previewVisible">
        <AnnouncementContent v-if="source.trim()" :content="source" :format="format" preview />
        <p v-else class="input-hint">{{ copy('emptyPreview') }}</p>
      </template>
    </div>
  </div>
</template>

<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, ref, useId } from 'vue'
import { useI18n } from 'vue-i18n'
import { uploadAnnouncementImage } from '@/api/admin/announcementImages'
import AnnouncementContent from '@/components/common/AnnouncementContent.vue'
import type { AnnouncementContentFormat } from '@/types'

const props = defineProps<{ disabled?: boolean; required?: boolean }>()
const source = defineModel<string>({ required: true })
const format = defineModel<AnnouncementContentFormat>('format', { default: 'markdown' })
const emit = defineEmits<{ uploading: [value: boolean] }>()

const { t } = useI18n()
const copy = (key: string, values: Record<string, unknown> = {}) => t('admin.announcements.contentEditor.' + key, values)
const id = useId()
const formatId = id + '-format'
const editorId = id + '-source'
const previewId = id + '-preview'
const imageHintId = id + '-image-hint'
const uploadErrorId = id + '-upload-error'

const imageTypes = ['image/png', 'image/jpeg', 'image/webp', 'image/gif']
const imageExtension = /\.(png|jpe?g|webp|gif)$/i
const maxImageSizeMiB = 5
const editor = ref<HTMLTextAreaElement>()
const filePicker = ref<HTMLInputElement>()
const imageButton = ref<HTMLButtonElement>()
const previewVisible = ref(false)
const uploading = ref(false)
const uploadError = ref('')
const locked = computed(() => props.disabled || uploading.value)
let uploadController: AbortController | undefined

onBeforeUnmount(() => uploadController?.abort())

function onFileSelected(event: Event) {
  const input = event.target as HTMLInputElement
  const file = input.files?.[0]
  input.value = ''
  if (file) void insertImage(file)
}

function onPaste(event: ClipboardEvent) {
  const clipboard = event.clipboardData
  if (!clipboard) return
  const images = Array.from(clipboard.files).filter(file => file.type.startsWith('image/'))
  if (images.length === 0) {
    for (const item of clipboard.items) {
      if (item.kind !== 'file' || !item.type.startsWith('image/')) continue
      const file = item.getAsFile()
      if (file) images.push(file)
    }
  }
  if (images.length === 0) return
  event.preventDefault()
  if (locked.value) return
  if (images.length > 1) {
    uploadError.value = 'tooManyImages'
    return
  }
  void insertImage(images[0])
}

function validateImage(file: File): string {
  if (file.type && file.type !== 'application/octet-stream') {
    if (!imageTypes.includes(file.type)) return 'invalidImageType'
  } else if (!imageExtension.test(file.name)) {
    return 'invalidImageType'
  }
  if (file.size === 0) return 'invalidImage'
  if (file.size > maxImageSizeMiB * 1024 * 1024) return 'imageTooLarge'
  return ''
}

function errorMessage(error: unknown): string {
  const status = error && typeof error === 'object' && 'status' in error ? error.status : undefined
  if (status === 413) return 'imageTooLarge'
  if (status === 415) return 'invalidImageType'
  if (status === 400) return 'invalidImage'
  return 'uploadFailed'
}

async function insertImage(file: File) {
  const textarea = editor.value
  if (locked.value || !textarea) return
  uploadError.value = validateImage(file)
  if (uploadError.value) return

  const originalSource = source.value
  const originalFormat = format.value
  const editorText = textarea.value
  const { selectionStart, selectionEnd } = textarea
  const controller = new AbortController()
  uploadController = controller
  uploading.value = true
  emit('uploading', true)

  let caret: number | undefined
  try {
    const url = await uploadAnnouncementImage(file, controller.signal)
    if (controller.signal.aborted) return
    if (props.disabled || source.value !== originalSource || format.value !== originalFormat) {
      uploadError.value = 'sourceChanged'
      return
    }

    const alt = copy('imageAlt').replace(/&/g, '&amp;').replace(/"/g, '&quot;')
    // Preserve selected text. Insert the image after the selection, or at a collapsed caret.
    const image = originalFormat === 'html'
      ? '<img src="' + url + '" alt="' + alt.replace(/</g, '&lt;') + '">'
      : '![' + alt.replace(/[\\[\]]/g, '\\$&') + '](' + url + ')'
    const position = Math.max(selectionStart, selectionEnd)
    source.value = editorText.slice(0, position) + image + editorText.slice(position)
    caret = position + image.length
  } catch (error) {
    if (!controller.signal.aborted) uploadError.value = errorMessage(error)
  } finally {
    if (!controller.signal.aborted) {
      uploadController = undefined
      uploading.value = false
      emit('uploading', false)
    }
  }

  await nextTick()
  if (editor.value !== textarea || props.disabled) return
  if (caret === undefined) {
    if (document.activeElement === document.body) imageButton.value?.focus()
    return
  }
  if ([document.body, imageButton.value, textarea].includes(document.activeElement as HTMLElement)) {
    textarea.focus()
  }
  textarea.setSelectionRange(caret, caret)
}
</script>
