<template>
  <Teleport :to="target || 'body'" :disabled="!target"><slot /></Teleport>
</template>

<script setup lang="ts">
import { inject, type ComputedRef } from 'vue'

// Filters and nested action components keep ownership of handlers and slots.
const target = inject<ComputedRef<HTMLElement | null | undefined> | null>('consoleActionHost', null)
</script>
