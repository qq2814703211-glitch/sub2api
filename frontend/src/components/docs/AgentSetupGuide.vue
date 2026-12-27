<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useDocsClient } from '@/composables/useDocsClient'
import { useI18n } from 'vue-i18n'
import { clientBase, protocols, phones, mobileProtocols, type Workflow } from '@/data/agentSetupGuides'
import DocsCopy from '@/components/docs/DocsCopy.vue'
import { docLink, type DocsUrls } from '@/utils/docsUrl'
import DocsCodeBlock from './DocsCodeBlock.vue'
import { getModelPlaza, type ModelPlazaGroup } from '@/api/modelPlaza'
import { useAppStore } from '@/stores/app'
import { useAuthStore } from '@/stores/auth'
import { agentCommands, shells, verifyCommand } from '@/data/agentCommands'

const props = defineProps<{ urls: DocsUrls }>()
const { locale, t } = useI18n()
const l = (zh: string, en: string) => locale.value === 'zh' ? zh : en
const { mobile, options, client, mode, os } = useDocsClient()
const base = computed(() => clientBase(client.value.id, mode.value, props.urls))
const filters = computed(() => ({ all: t('docs.all'), terminal: l('终端', 'Terminal'), ide: 'IDE', extension: l('扩展', 'Extensions'), desktop: l('桌面应用', 'Desktop apps') }))
const filter = ref<Workflow | 'all'>('all')
const filtered = computed(() => options.value.filter(c => filter.value === 'all' ? c.id !== 'ccswitch-ecosystem' || client.value.id === c.id : c.workflows.includes(filter.value)))
watch(client, () => {
  if (!filtered.value.includes(client.value)) filter.value = 'all'
})
const model = ref('')
const app = useAppStore()
const auth = useAuthStore()
const groups = ref<ModelPlazaGroup[]>([])
const step = ref(0)
const steps = computed(() => [
  l('在 API 密钥中选有对应权限的分组，新建或使用已有密钥。', 'Open API Keys. Create or choose a key in an eligible group.'),
  client.value.steps,
  `${protocols[mode.value].name} · ${base.value} — ` + l('填入 API Key，选择列表中的模型并保存。', 'Enter the API key, select a listed model and save.'),
  l('切换到刚保存的配置，先验证连接，再发送简短消息。在使用记录中核对请求。', 'Activate the new profile, verify connectivity, then send a short message and check usage.')
])
watch([client, mode], () => { model.value = ''; step.value = 0 })
// The public catalog is only a hint, never evidence of a particular key’s access.
watch(() => [app.cachedPublicSettings?.model_plaza_enabled, app.cachedPublicSettings?.model_plaza_require_auth,
  auth.isAuthenticated, app.backendModeEnabled] as const, async ([enabled, gated, signedIn, backendOnly], _, cleanup) => {
  groups.value = []
  model.value = ''
  if (!enabled || backendOnly || (!signedIn && gated !== false)) return
  const controller = new AbortController()
  cleanup(() => controller.abort())
  try {
    const data = await getModelPlaza({ signal: controller.signal })
    if (!controller.signal.aborted) groups.value = data.groups
  } catch { /* key-specific discovery below also works without the plaza */ }
}, { immediate: true })
const choices = computed(() => {
  const platform = client.value.id === 'grok-build' || mode.value === 'grok' ? 'grok' : mode.value === 'claude' ? 'anthropic'
    : mode.value === 'gemini' ? 'gemini' : 'openai'
  return groups.value.map(group => ({ id: group.id, name: group.name,
    models: group.models.filter(m => (m.platform || group.platform) === platform && /^[a-zA-Z0-9][a-zA-Z0-9._:/@-]{0,127}$/.test(m.name)
      && !/(image|video|tts|ocr|embedding|audio|whisper|imagine|realtime)/i.test(m.name)).map(m => m.name)
  })).filter(g => g.models.length)
})
const snippets = computed(() => agentCommands(client.value.id, os.value, base.value, mode.value, model.value))
function target(agent: string, protocol?: string) {
  const to = docLink('agent-setup', 'pick-your-agent', agent)
  return { ...to, query: { ...to.query, protocol, os: phones.some(p => p.id === agent) ? undefined : os.value } }
}
</script>

<template>
  <div class="setup">
    <div class="row choices" :aria-label="t('docs.device')">
      <RouterLink v-for="device in ['desktop','mobile']" :key="device" class="btn btn-secondary" :class="{ selected: mobile === (device === 'mobile') }"
        :aria-current="mobile === (device === 'mobile') ? 'true' : undefined"
        :to="target(device === 'mobile' ? 'chatbox' : 'claude-code')">{{ t('docs.' + device) }}</RouterLink>
    </div>
    <div v-if="!mobile" class="row choices" :aria-label="t('docs.filter')">
      <button v-for="(name, id) in filters" :key="id" type="button" class="btn btn-ghost" :aria-pressed="id === filter" @click="filter = id">{{ name }}</button>
    </div>
    <div :id="mobile ? 'mobile-apps' : undefined" class="row choices clients" :class="{ phones: mobile }" :aria-label="t('docs.client')">
      <RouterLink v-for="item in filtered" :key="item.id" :to="target(item.id)" class="btn btn-secondary"
        :aria-current="item.id === client.id ? 'true' : undefined" :class="{ selected: item.id === client.id }">
        {{ item.name }} <small v-if="item.platforms">{{ item.platforms }}</small>
      </RouterLink>
    </div>
    <details v-if="!mobile && filter === 'all' && client.id !== 'ccswitch-ecosystem'" class="compat">
      <summary>{{ t('docs.other') }}</summary>
      <p>{{ options.find(c => c.id === 'ccswitch-ecosystem')?.steps }}</p>
    </details>
    <h3>{{ client.name }}</h3>
    <p>{{ client.steps }}</p>
    <div class="row choices" :aria-label="t('docs.protocol')">
      <RouterLink v-for="m in client.modes" :key="m" :to="target(client.id, m)" class="btn btn-secondary"
        :aria-current="mode === m ? 'true' : undefined" :class="{ selected: mode === m }">{{ protocols[m].name }}</RouterLink>
    </div>
    <div class="endpoint">
      <strong>Base URL</strong>
      <DocsCopy :text="base"><code data-base>{{ base }}</code></DocsCopy>
      <strong>POST</strong><code>{{ protocols[mode].path }}</code>
    </div>
    <p v-if="client.id === 'cc-switch'">{{ l('OpenAI 选 Codex（HTTP 或 WebSocket），Grok 选 Grok Build。组合分组按目标选择 Claude、Codex 或 Gemini。Antigravity 分组的 Claude 和 Gemini 要在根地址后加 /antigravity。导入后核对模型 ID。', 'Choose Codex (HTTP or WebSocket) for OpenAI and Grok Build for Grok. For composite groups choose Claude, Codex or Gemini. Append /antigravity to the root for Claude and Gemini in Antigravity groups. Check the imported model ID.') }}</p>
    <p>{{ l('API Key 填本人的推理密钥。Model ID 以该密钥查出的列表为准，不要使用控制台登录令牌。', 'Use your inference key as API Key and choose a Model ID from its list. Do not paste your console session token.') }}</p>
    <RouterLink class="btn btn-primary" to="/keys">{{ t('docs.keys') }}</RouterLink>
    <div :id="mobile ? 'mobile-quickstart' : 'site-ccswitch-workflow'" class="walkthrough">
      <div class="row spread"><strong>{{ t('docs.demo') }}</strong>{{ step + 1 }} / {{ steps.length }}</div>
      <p aria-live="polite">{{ steps[step] }}</p>
      <div class="row spread">
        <button type="button" class="btn btn-secondary" :disabled="step === 0" @click="step--">← {{ l('上一步', 'Back') }}</button>
        <button type="button" class="btn btn-primary" @click="step = (step + 1) % steps.length">{{ step === steps.length - 1 ? t('docs.reset') : l('下一步', 'Next') }} →</button>
      </div>
    </div>
    <div v-if="choices.length" class="docs-model">
      <label for="docs-model-id">{{ t('docs.model') }}</label>
      <select id="docs-model-id" v-model="model" class="input">
        <option value="">{{ l('使用环境变量 MODEL_ID', 'Use MODEL_ID') }}</option>
        <optgroup v-for="group in choices" :key="group.id" :label="group.name">
          <option v-for="name in group.models" :key="name" :value="name">{{ name }}</option>
        </optgroup>
      </select>
      <DocsCopy v-if="model" :text="model" />
    </div>
    <div v-if="!mobile" class="row choices" :aria-label="t('docs.shell')">
      <RouterLink v-for="(name, id) in shells" :key="id" class="btn btn-secondary" :class="{ selected: os === id }"
        :aria-current="os === id ? 'true' : undefined"
        :to="{ path: '/docs', query: { page: 'agent-setup', agent: client.id, os: id, protocol: mode }, hash: snippets.length ? '#commands' : '#verify' }">{{ name }}</RouterLink>
    </div>
    <div id="verify">
      <h3>{{ t('docs.verify') }}</h3>
      <p>{{ mobile ? l('保存后获取模型。如果列表为空，在电脑终端使用同一密钥核对。', 'Fetch models after saving. If empty, check with the same key in a desktop terminal.') : l('将推理密钥设为 API_KEY，用下面的命令获取模型。确认所选 ID 在返回的列表中。', 'Set API_KEY to your inference key. Run this command and check that your ID is listed.') }}</p>
      <DocsCodeBlock :examples="{ [shells[mobile ? 'unix' : os]]: verifyCommand(mobile ? 'unix' : os, mode, urls) }" />
    </div>
    <div v-if="snippets.length" id="commands">
      <h3>{{ t('docs.commands') }}</h3>
      <p>{{ l('先设置环境变量 API_KEY 和 MODEL_ID。配置文件中的 MODEL_ID 要换成实际名称，不能直接照填。', 'Set API_KEY and MODEL_ID in your environment first. Replace MODEL_ID in files with the actual name.') }}</p>
      <DocsCodeBlock v-for="item in snippets" :key="item.label" :examples="{ [item.label]: item.code }" />
    </div>
    <template v-if="mobile">
      <h3 id="mobile-protocols">{{ l('手机端地址速查', 'Mobile endpoints') }}</h3>
      <div class="matrix" tabindex="0">
        <table>
          <thead><tr><th>App</th><th v-for="m in mobileProtocols" :key="m">{{ protocols[m].name }}</th></tr></thead>
          <tbody><tr v-for="phone in phones" :key="phone.id"><th>{{ phone.name }}</th>
            <td v-for="m in mobileProtocols" :key="m"><DocsCopy small :text="clientBase(phone.id, m, urls)">{{ clientBase(phone.id, m, urls) }}</DocsCopy></td>
          </tr></tbody>
        </table>
      </div>
    </template>
    <details :id="mobile ? 'mobile-faq' : 'troubleshooting'">
      <summary>{{ l('连不上或找不到模型？', 'Connection or model not found?') }}</summary>
      <p>{{ l('核对最终地址与上方 POST 路径，排除重复版本号。检查旧环境变量、分组和额度。保存后重启客户端。', 'Compare the final URL with the POST path above. Remove duplicate versions, check stale variables, group and quota, then restart the client.') }}</p>
      <RouterLink class="btn btn-secondary" to="/docs?page=streaming#stream-errors">{{ l('按状态码排查', 'Troubleshoot by status') }}</RouterLink>
    </details>
  </div>
</template>
