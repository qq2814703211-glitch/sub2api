<script setup lang="ts">
import Pagination from '@/components/common/Pagination.vue'
import { pageSize } from '@/api/teamCollaboration'

const page = defineModel<number>({ required: true })
defineProps<{ total: number }>()
</script>

<template>
  <Pagination
    v-if="total > pageSize || page > 1"
    v-model:page="page"
    :total="total"
    :page-size="pageSize"
    :show-page-size-selector="false"
  />
</template>
