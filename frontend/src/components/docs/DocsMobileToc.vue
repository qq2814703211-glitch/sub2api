<script setup lang="ts">
import { ref } from 'vue'
import { useI18n } from 'vue-i18n'
import Icon from '@/components/icons/Icon.vue'
const { t } = useI18n()
const drawer = ref<HTMLDialogElement>()
</script>

<template>
  <button class="drawer-trigger" :aria-label="t('docs.toc')" @click="drawer?.showModal()"><Icon name="menu" /></button>
  <dialog ref="drawer" class="drawer" :aria-label="t('docs.toc')" @click.self="drawer?.close()">
    <div @click="($event.target as Element).closest('a') && drawer?.close()">
      <div class="row spread"><strong>{{ t('docs.toc') }}</strong>
        <button :aria-label="t('docs.close')" @click="drawer?.close()"><Icon name="x" /></button>
      </div>
      <slot />
    </div>
  </dialog>
</template>
