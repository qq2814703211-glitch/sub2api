import type { Protocol } from './agentSetupGuides'
import type { DocsUrls } from '@/utils/docsUrl'

export const shells = { unix: 'macOS / Linux', powershell: 'PowerShell', cmd: 'CMD' }
export type Shell = keyof typeof shells
export interface Snippet { label: string; code: string }

export function verifyCommand(os: Shell, mode: Protocol, urls: DocsUrls) {
  const header = mode === 'gemini' ? 'x-goog-api-key' : mode === 'claude' ? 'x-api-key' : 'Authorization'
  const prefix = header === 'Authorization' ? 'Bearer ' : ''
  const url = `${mode === 'gemini' ? urls.beta : urls.v1}/models`
  if (os === 'powershell') return `Invoke-RestMethod -Uri "${url}" -Headers @{ "${header}" = "${prefix}$env:API_KEY" }`
  const key = os === 'cmd' ? '%API_KEY%' : '${API_KEY:?}'
  return `${os === 'cmd' ? 'curl.exe' : 'curl'} -sS "${url}" -H "${header}: ${prefix}${key}"`
}

export function agentCommands(id: string, os: Shell, base: string, mode: Protocol, model: string): Snippet[] {
  const home = os === 'unix' ? '~/' : os === 'cmd' ? '%USERPROFILE%\\' : '$HOME\\'
  const file = (path: string) => home + (os === 'unix' ? path : path.replace(/\//g, '\\'))
  const variable = (name: string) => os === 'cmd' ? `%${name}%` : os === 'powershell' ? `$env:${name}` : `$${name}`
  const key = variable('API_KEY')
  const modelId = model || 'MODEL_ID'
  const selected = model || variable('MODEL_ID')
  const assign = (name: string, value: string) => {
    if (os === 'cmd') return `set "${name}=${value}"`
    if (os === 'powershell') return `$env:${name} = ${value.startsWith('$env:') ? value : `"${value}"`}`
    return `export ${name}="${value}"`
  }
  const unset = (name: string) => os === 'cmd' ? `set "${name}="` : os === 'powershell'
    ? `Remove-Item Env:${name} -ErrorAction SilentlyContinue` : `unset ${name}`
  const shell = (...lines: string[]) => ({ label: shells[os], code: lines.join('\n') })
  const json = (label: string, value: object) => ({ label, code: JSON.stringify(value, null, 2) })
  switch (id) {
    case 'claude-code': return [shell(unset('ANTHROPIC_API_KEY'), assign('ANTHROPIC_BASE_URL', base),
      assign('ANTHROPIC_AUTH_TOKEN', key), assign('ANTHROPIC_MODEL', selected), 'claude')]
    case 'codex': return [
      { label: file('.codex/config.toml'), code: [
        'model_provider = "gateway"', `model = "${modelId}"`, '', '[model_providers.gateway]',
        'name = "Gateway"', `base_url = "${base}"`, 'wire_api = "responses"', 'env_key = "API_KEY"',
        'requires_openai_auth = false', 'supports_websockets = false'
      ].join('\n') }, shell(`codex -m "${selected}"`)]
    case 'gemini-cli': return [shell(unset('GOOGLE_API_KEY'), unset('GOOGLE_GENAI_USE_VERTEXAI'),
      assign('GOOGLE_GEMINI_BASE_URL', base), assign('GEMINI_API_KEY', key), assign('GEMINI_MODEL', selected),
      `gemini -m "${selected}"`)]
    case 'grok-build': return [shell(assign('GROK_MODELS_BASE_URL', base), assign('XAI_API_KEY', key), `grok -m "${selected}"`),
      { label: file('.grok/config.toml'), code: [
        '[endpoints]', `models_base_url = "${base}"`, `models_list_url = "${base}/models"`, '',
        '[auth]', 'preferred_method = "api_key"', '', `[model."${modelId}"]`, `model = "${modelId}"`,
        'env_key = "XAI_API_KEY"', 'api_backend = "responses"', '', '[models]', `default = "${modelId}"`
      ].join('\n') }]
    case 'opencode': return [json('opencode.json', { provider: { gateway: {
      npm: mode === 'claude' ? '@ai-sdk/anthropic' : mode === 'gemini' ? '@ai-sdk/google'
        : mode === 'responses' ? '@ai-sdk/openai' : '@ai-sdk/openai-compatible', name: 'Gateway',
      options: { baseURL: base, apiKey: '{env:API_KEY}' }, models: { [modelId]: { name: modelId } }
    } } }), shell('opencode')]
    case 'openclaw': return [json('openclaw.json', { models: { mode: 'merge', providers: { gateway: {
      baseUrl: base, apiKey: '${API_KEY}', api: mode === 'claude' ? 'anthropic-messages' : 'openai-completions',
      models: [{ id: modelId, name: modelId }]
    } } } }), shell('openclaw models list')]
    default: return []
  }
}
