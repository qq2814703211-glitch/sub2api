import type { Translate } from './apiDocs'
import type { DocsUrls } from '@/utils/docsUrl'

export const protocols = {
  openai: { name: 'OpenAI · Chat', path: '/v1/chat/completions' },
  grok: { name: 'Grok Build', path: '/v1/responses' },
  responses: { name: 'OpenAI · Responses', path: '/v1/responses' },
  claude: { name: 'Anthropic · Messages', path: '/v1/messages' },
  gemini: { name: 'Gemini', path: '/v1beta/models/{model}:generateContent' }
}
export type Protocol = keyof typeof protocols
export const mobileProtocols: Protocol[] = ['openai', 'claude', 'gemini']
export const phones = [
  { id: 'chatbox', name: 'Chatbox', platforms: 'iOS · Android' },
  { id: 'kelivo', name: 'Kelivo', platforms: 'iOS · Android · HarmonyOS' },
  { id: 'rikkahub', name: 'RikkaHub', platforms: 'Android' },
  { id: 'cherry-studio-mobile', name: 'Cherry Studio Mobile', platforms: 'iOS · Android' }
]
export type Workflow = 'terminal' | 'ide' | 'extension' | 'desktop' | 'mobile'
export interface Client {
  id: string
  name: string
  workflows: Workflow[]
  modes: Protocol[]
  steps: string
  platforms?: string
}

export function clients(l: Translate): Client[] {
  const phoneSteps: Record<string, string> = {
    chatbox: l('设置 → 模型提供方 → 添加。选择对应的 API 兼容模式，API 路径留空，打开「改善网络兼容性」。Gemini 会自动附加 /v1beta。', 'Settings → Model Provider → Add. Pick the matching API compatibility mode, leave API Path empty and enable Improve Network Compatibility. Gemini appends /v1beta automatically.'),
    kelivo: l('设置 → 服务商 → 添加。选择协议，核对请求预览里只有一个版本路径，然后获取模型。', 'Settings → Providers → Add. Select the protocol, check the preview for a single version segment, then fetch models.'),
    rikkahub: l('设置 → 提供商 → 新增。填完整版本地址，末尾不加斜杠。保存后添加模型并在助手中选用。', 'Settings → Providers → Add. Include the version and omit the trailing slash. Save, add a model and select it in the assistant.'),
    'cherry-studio-mobile': l('设置 → 模型服务 → 添加提供商。选择协议，不要把完整请求路径粘进 API 地址。保存后在会话中切换模型。', 'Settings → Model Services → Add Provider. Choose a protocol, omit the final request path and switch models in the chat after saving.')
  }
  return [
    { id: 'claude-code', name: 'Claude Code', workflows: ['terminal','extension'], modes: ['claude'],
      steps: l('在新终端设置 Anthropic 环境变量，再启动 claude。用 /status 核对服务地址；编辑器扩展需从相同环境启动。', 'Set Anthropic variables in a fresh terminal, launch claude and check /status. Launch the editor from the same environment for its extension.') },
    { id: 'codex', name: 'Codex', workflows: ['terminal','desktop','extension'], modes: ['responses'],
      steps: l('备份并合并 config.toml，顶层配置写在第一个表之前。让启动 Codex 的进程能读取 API_KEY，再执行 codex。扩展或桌面版修改后需重启。', 'Back up and merge config.toml. Put top-level keys before the first table. Make API_KEY available to the launching process, then run codex. Restart the extension or desktop app after changes.') },
    { id: 'gemini-cli', name: 'Gemini CLI', workflows: ['terminal'], modes: ['gemini'],
      steps: l('选择 Gemini API Key 登录方式，不要选 Vertex AI。只填网关根地址；CLI 会自己加 /v1beta。', 'Choose Gemini API Key, not Vertex AI. Enter the bare gateway root; the CLI appends /v1beta.') },
    { id: 'grok-build', name: 'Grok Build', workflows: ['terminal'], modes: ['responses'],
      steps: l('选择能使用 Grok 的分组。用环境变量或合并配置文件设置模型地址，再启动 grok。', 'Choose a Grok-enabled group. Set the model endpoint in your shell or merge the configuration file, then run grok.') },
    { id: 'opencode', name: 'OpenCode', workflows: ['terminal'], modes: ['openai','claude','gemini','responses'],
      steps: l('在项目的 opencode.json 中合并 provider，启动 opencode，输入 /models 选择对应模型。', 'Merge the provider into the project’s opencode.json, start opencode and select it with /models.') },
    { id: 'claude-desktop', name: 'Claude Desktop', workflows: ['desktop'], modes: ['claude'],
      steps: l('仅在 CC Switch 提供 Claude Desktop 网关模式时使用。进入 Claude Desktop → 添加供应商 → Anthropic，填根地址并启用，再完全退出并重启桌面端。普通登录框不能填推理密钥。', 'Requires the Claude Desktop gateway mode in CC Switch. Choose Claude Desktop → Add Provider → Anthropic, enter the root, activate and fully restart the app. The normal sign-in form does not take an inference key.') },
    { id: 'openclaw', name: 'OpenClaw', workflows: ['terminal','desktop'], modes: ['openai','claude'],
      steps: l('将 models 合并到 openclaw.json，在网关进程中设置 API_KEY。重启网关后选 gateway 下的模型。', 'Merge models into openclaw.json and set API_KEY in the gateway process. Restart the gateway and choose the model under gateway.') },
    { id: 'cc-switch', name: 'CC Switch', workflows: ['desktop'], modes: ['claude','responses','gemini','grok'],
      steps: l('进入「API 密钥」。如果密钥行显示导入按钮，先核对本机 CC Switch 和目标应用，再由本人确认。没有按钮时，在 CC Switch 手动新建供应商。', 'Open API Keys. If the key row offers import, confirm the local CC Switch app and target first. Otherwise add a provider manually in CC Switch.') },
    { id: 'ccswitch-ecosystem', name: l('其他兼容工具', 'Other compatible tools'), workflows: ['terminal'], modes: ['openai','claude'],
      steps: l('Hermes、Pi、MiniMax Code、Kimi Code、DeepSeek Harness、Antigravity 和 Oh My Pi 不在本站一键导入列表。仅当本地版本允许自定义供应商时，选择相同协议，手动填入地址和模型 ID。Antigravity 前缀仅供该分组，不能据此推断客户端兼容。', 'No one-click import for Hermes, Pi, MiniMax Code, Kimi Code, DeepSeek Harness, Antigravity or Oh My Pi. Only use builds with custom provider support. Match the protocol and manually enter the address and model ID. The Antigravity group prefix alone does not imply client support.') },
    { id: 'cursor', name: 'Cursor', workflows: ['ide'], modes: ['openai'],
      steps: l('Settings → Models → OpenAI API Key。打开 Override OpenAI Base URL，添加模型并执行 Verify。仅用于允许自定义端点的模型，地址须能从客户端服务访问。', 'Settings → Models → OpenAI API Key. Enable Override OpenAI Base URL, add a model and Verify. Only use supported custom endpoints reachable from the client service.') },
    { id: 'vscode', name: 'VS Code · Cline / Roo Code', workflows: ['extension','ide'], modes: ['openai','claude'],
      steps: l('扩展设置 → API Provider，选 OpenAI Compatible 或 Anthropic 自定义地址，填写 Model ID 后保存。Claude Code 和 Codex 扩展按各自指南配置。', 'Extension settings → API Provider. Pick OpenAI Compatible or Anthropic with a custom URL, set Model ID and save. For the Claude Code and Codex extensions use their own guides.') },
    ...phones.map((phone): Client => ({ ...phone, workflows: ['mobile'], modes: mobileProtocols, steps: phoneSteps[phone.id] }))
  ]
}

export function clientBase(client: string, mode: Protocol, urls: DocsUrls): string {
  if (mode === 'gemini') return client === 'chatbox' || client === 'gemini-cli' || client === 'cc-switch' ? urls.root : urls.beta
  if (mode === 'claude' && client !== 'opencode' && !phones.some(p => p.id === client)) return urls.root
  if (mode === 'responses' && client === 'cc-switch') return urls.root
  return urls.v1
}
