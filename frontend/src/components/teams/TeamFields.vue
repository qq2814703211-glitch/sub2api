<script setup lang="ts">
import type { Settings } from '@/api/teamCollaboration'
import { useTeam } from './useTeam'
const form = defineModel<Settings>({ required: true })
const { tr } = useTeam()
defineProps<{ owner?: boolean; admin?: boolean }>()
</script>
<template>
  <label class="input-label min-w-0 space-y-1"
    >{{ tr('name') }}<input v-model.trim="form.name" class="input" maxlength="100" required name="name"
  /></label>
  <label class="input-label min-w-0 space-y-1" v-if="!admin"
    >{{ tr('description')
    }}<textarea v-model.trim="form.description" class="input" rows="2" maxlength="1000" />
  </label>
  <div v-if="owner || admin" class="grid min-w-0 gap-4" :class="{ 'sm:grid-cols-2': owner }">
    <label class="input-label min-w-0 space-y-1" v-if="owner"
      >{{ tr('maxMembers')
      }}<input
        v-model.number="form.max_members"
        type="number"
        min="1"
        max="10000"
        class="input"
        required
    /></label>
    <label class="input-label min-w-0 space-y-1"
      >{{ tr('maxKeys')
      }}<input
        v-model.number="form.max_api_keys"
        type="number"
        min="1"
        max="10000"
        class="input"
        required
    /></label>
  </div>
  <div v-if="owner" class="grid min-w-0 gap-4 sm:grid-cols-2">
    <label class="input-label min-w-0 space-y-1"
      >{{ tr('daily')
      }}<input
        v-model.number="form.daily_limit_usd"
        type="number"
        step="0.00000001"
        min="0"
        max="1000000000"
        class="input"
        :placeholder="tr('unlimited')"
    /></label>
    <label class="input-label min-w-0 space-y-1"
      >{{ tr('monthly')
      }}<input
        v-model.number="form.monthly_limit_usd"
        type="number"
        step="0.00000001"
        min="0"
        max="1000000000"
        class="input"
        :placeholder="tr('unlimited')"
    /></label>
  </div>
  <label class="input-label flex items-center gap-2"
    ><input v-model="form.allow_member_key_creation" type="checkbox" class="h-4 w-4 rounded text-primary-700 focus:ring-primary-500" />{{ tr('allow') }}</label
  >
</template>
