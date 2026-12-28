<template>
  <span v-if="measureOnly && (imageSrc || brandIcon)" class="h-4 w-4 shrink-0" aria-hidden="true"></span>
  <img
    v-else-if="imageSrc && imageSrc !== failedSrc"
    :key="imageSrc"
    :src="imageSrc"
    class="h-4 w-4 shrink-0 object-contain"
    width="16"
    height="16"
    alt=""
    loading="lazy"
    aria-hidden="true"
    @error="failedSrc = ($event.currentTarget as HTMLImageElement).getAttribute('src')"
  >
  <component
    :is="brandIcon"
    v-else-if="brandIcon"
    class="h-4 w-4 shrink-0"
    aria-hidden="true"
    focusable="false"
  />
  <span v-else-if="imageSrc" class="h-4 w-4 shrink-0" aria-hidden="true"></span>
</template>

<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { IconBrandQq, IconBrandTelegram, IconBrandWechat } from '@tabler/icons-vue'
import { buildApiUrl } from '@/api/url'
import type { CustomHeaderButton } from '@/types'
import { isUploadedAnnouncementImageURL } from '@/utils/announcementImage'

const props = defineProps<{ icon: CustomHeaderButton['icon']; iconUrl?: string; measureOnly?: boolean }>()
const imageSrc = computed(() => isUploadedAnnouncementImageURL(props.iconUrl) ? buildApiUrl(props.iconUrl) : null)
const failedSrc = ref<string | null>(null)
watch(imageSrc, () => { failedSrc.value = null })

const icons = new Map<CustomHeaderButton['icon'], typeof IconBrandQq>([
  ['qq', IconBrandQq],
  ['wechat', IconBrandWechat],
  ['telegram', IconBrandTelegram],
])
const brandIcon = computed(() => icons.get(props.icon))
</script>
