<script setup lang="ts">
import { ref } from 'vue'
import { useI18n } from 'vue-i18n'
import Icon from '@/components/icons/Icon.vue'
const { t } = useI18n()
const drawer = ref<HTMLDialogElement>()
function closeAfterNavigation(event: MouseEvent) {
  if (!event.metaKey && !event.ctrlKey && !event.shiftKey && !event.altKey
    && event.target instanceof Element && event.target.closest('a')) drawer.value?.close()
}
</script>

<template>
  <button type="button" class="btn btn-ghost btn-icon drawer-trigger" aria-haspopup="dialog" :aria-label="t('docs.toc')" @click="drawer?.showModal()">
    <Icon name="menu" size="md" />
  </button>
  <dialog ref="drawer" class="drawer" :aria-label="t('docs.toc')" @click.self="drawer?.close()">
    <div class="row spread docs-drawer-header">
      <strong>{{ t('docs.toc') }}</strong>
      <button type="button" class="btn btn-ghost btn-icon" :aria-label="t('docs.close')" autofocus @click="drawer?.close()">
        <Icon name="x" size="md" />
      </button>
    </div>
    <div class="docs-drawer-body" @click="closeAfterNavigation">
      <slot />
    </div>
  </dialog>
</template>
