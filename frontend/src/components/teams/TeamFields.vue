<script setup lang="ts">
import type { Settings } from '@/api/teamCollaboration'
import { useTeam } from './useTeam'
const form = defineModel<Settings>({ required: true })
const { tr } = useTeam()
defineProps<{ owner?: boolean; admin?: boolean }>()
</script>
<template>
  <label
    >{{ tr('name') }}<input v-model.trim="form.name" class="input" maxlength="100" required name="name"
  /></label>
  <label v-if="!admin"
    >{{ tr('description')
    }}<textarea v-model.trim="form.description" class="input" rows="2" maxlength="1000" />
  </label>
  <div v-if="owner || admin" :class="{ duo: owner }">
    <label v-if="owner"
      >{{ tr('maxMembers')
      }}<input
        v-model.number="form.max_members"
        type="number"
        min="1"
        max="10000"
        class="input"
        required
    /></label>
    <label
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
  <div v-if="owner" class="duo">
    <label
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
    <label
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
  <label class="check"
    ><input v-model="form.allow_member_key_creation" type="checkbox" />{{ tr('allow') }}</label
  >
</template>
