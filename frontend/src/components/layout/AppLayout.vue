<template>
  <div class="console-shell" :style="{ '--console-rail': sidebarCollapsed ? '4rem' : '16rem' }" :class="fullBleed ? 'h-screen overflow-hidden' : 'min-h-screen'">
    <!-- Sidebar -->
    <AppSidebar />

    <!-- Main Content Area -->
    <div
      class="console-panel relative min-w-0"
      :inert="appStore.mobileOpen"
      :class="[
        fullBleed ? 'flex h-screen flex-col overflow-hidden' : 'min-h-screen'
      ]"
    >
      <!-- Header -->
      <AppHeader docked />

      <!-- Main Content -->
      <main class="console-content" :class="fullBleed ? 'flex-1 min-h-0 overflow-hidden p-0' : 'p-4 md:p-6'">
        <slot />
      </main>
    </div>
  </div>
</template>

<script setup lang="ts">
import '@/styles/onboarding.css'
import { computed, onMounted, watch } from 'vue'
import { useAppStore } from '@/stores'
import { useAuthStore } from '@/stores/auth'
import { useOnboardingTour } from '@/composables/useOnboardingTour'
import { useOnboardingStore } from '@/stores/onboarding'
import AppSidebar from './AppSidebar.vue'
import AppHeader from './AppHeader.vue'

withDefaults(
  defineProps<{
    fullBleed?: boolean
  }>(),
  {
    fullBleed: false
  }
)

const appStore = useAppStore()
const authStore = useAuthStore()
const sidebarCollapsed = computed(() => appStore.sidebarCollapsed)
const railPreference = 'console.sidebarCollapsed'
try {
  if (localStorage.getItem(railPreference) === 'true') appStore.setSidebarCollapsed(true)
} catch { /* Storage may be disabled. Keep the session state. */ }
watch(sidebarCollapsed, value => {
  try { localStorage.setItem(railPreference, String(value)) } catch { /* session only */ }
}, { flush: 'sync' })
const isAdmin = computed(() => authStore.user?.role === 'admin')

const { replayTour } = useOnboardingTour({
  storageKey: isAdmin.value ? 'admin_guide' : 'user_guide',
  autoStart: true
})

const onboardingStore = useOnboardingStore()

onMounted(() => {
  onboardingStore.setReplayCallback(replayTour)
})

defineExpose({ replayTour })
</script>