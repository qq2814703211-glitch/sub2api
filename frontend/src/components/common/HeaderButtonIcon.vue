<template>
  <component
    :is="icons[icon]"
    v-if="icon && icons[icon]"
    class="h-4 w-4 shrink-0"
    aria-hidden="true"
    focusable="false"
  />
</template>

<script setup lang="ts">
import { IconBrandQq, IconBrandTelegram, IconBrandWechat } from '@tabler/icons-vue'
import type { CustomHeaderButton } from '@/types'

defineProps<{ icon: CustomHeaderButton['icon'] }>()

const icons = {
  qq: IconBrandQq,
  wechat: IconBrandWechat,
  telegram: IconBrandTelegram,
}
</script>
