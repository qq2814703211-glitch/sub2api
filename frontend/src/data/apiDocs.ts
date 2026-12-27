import { docsExamples } from './docsExamples'
import type { DocsUrls } from '@/utils/docsUrl'

export type Translate = (zh: string, en: string) => string
export type Examples = Record<string, string>
export interface Section {
  id: string
  title: string
  text: string
  fields?: Record<string, string>
  examples?: Examples
  links?: Record<string, string>
}
export interface Page {
  id: string
  group: string
  title: string
  aliases: string
  sections: Section[]
}

export function apiDocs(l: Translate, urls: DocsUrls): Page[] {
  const { v1, beta, panel } = urls
  const start = l('入门', 'Getting started')
  const guides = l('使用指南', 'Guides')
  const media = l('图像与视频', 'Media')
  const account = l('账户', 'Account')
  const ref = l('接口参考', 'API reference')
  const clients = l('客户端', 'Clients')
  const model = l('从当前推理密钥的模型列表中选择与任务匹配的 ID，设为 MODEL_ID。', 'Set MODEL_ID to a compatible ID from the inference key’s model list.')
  const key = l('将推理密钥保存为本地环境变量 API_KEY。别把密钥放进链接或前端代码。', 'Set API_KEY locally to your inference key. Keep it out of URLs and browser code.')
  const stream = l('布尔值。设为 true 时按 SSE 读取。', 'Boolean. Use true for SSE.')
  const messages = l('消息数组，每项包含 role 和 content。', 'Array of messages with role and content.')
  const prompt = l('描述主体、场景和风格。', 'Describe the subject, setting and style.')
  const pages: Page[] = []
  const samples = docsExamples(urls)
  function add(group: string, id: string, title: string, aliases: string, ...sections: Section[]) {
    pages.push({ group, id, title, aliases, sections })
  }
  function section(id: string, title: string, text: string, fields?: Section['fields'], links?: Section['links']): Section {
    return { id, title, text, fields, links, examples: samples[id] }
  }
  const roots = { '/v1': v1, '/v1beta': beta, '/api/v1': panel }
  add(start, 'quick-start', l('首次调用 API', 'Your first API request'), '快速开始 quick start curl',
    section('connection', l('选择接入地址', 'Choose an endpoint'),
      l('OpenAI 兼容接口和 Anthropic Messages 用 /v1，Gemini 原生接口用 /v1beta。控制台单独使用 /api/v1。', 'Use /v1 for OpenAI-compatible APIs and Anthropic Messages, /v1beta for native Gemini, and /api/v1 for the console only.'), roots),
    section('before-you-start', l('创建密钥，查看可用模型', 'Create a key and list models'),
      l('登录后在「API 密钥」选择有权限的分组，检查余额或订阅。', 'Sign in, choose an eligible group in API Keys and check your balance or subscription. ') + key,
      undefined, { '/keys': l('API 密钥', 'API keys'), '/docs?page=agent-setup': l('接入指南', 'Client setup') }),
    section('first-request', l('发送第一条消息', 'Send a message'), model + l(' 这里用 Chat Completions；其他协议见接口参考。', ' This example uses Chat Completions. See API reference for other protocols.'), { model, messages }),
    section('read-response', l('读取响应', 'Read the reply'), l('读取 choices[0].message.content。若只收到错误，保留状态码和请求 ID，切勿提交完整请求头。', 'Read choices[0].message.content. For errors, keep the status and request ID, never the full headers.'), undefined,
      { '/docs?page=streaming#stream-errors': l('排查错误', 'Troubleshooting'), '/usage': l('查看用量', 'View usage') }))
  add(start, 'authentication', l('密钥与鉴权', 'Keys and authentication'), '认证 auth 401 token',
    section('bearer', 'Authorization: Bearer', key, { Authorization: 'Bearer $API_KEY' }),
    section('anthropic-auth', 'Anthropic Messages', l('使用支持 Messages 的分组。SDK 会补 /v1/messages，Base URL 填站点网关根地址。', 'Choose a Messages group. The SDK appends /v1/messages; give it the gateway root.'), { 'x-api-key': '$API_KEY', 'anthropic-version': '2023-06-01' }),
    section('gemini-auth', 'Gemini', l('原生请求使用 x-goog-api-key 头；地址中不要传 key。', 'Send x-goog-api-key in a header, not a query string.'), { 'x-goog-api-key': '$API_KEY' }),
    section('safe-config', l('面板与推理分开', 'Separate console and inference'), l('控制台使用登录会话。个人接口密钥仅用于已授权的本人面板操作，不能替代推理密钥或管理员凭证。不要与团队成员共享登录令牌。', 'Use a signed-in session for the console. Personal access keys are for permitted operations on your own panel, not inference or administration. Never share a session token with a team.')))
  add(start, 'models', l('模型与价格', 'Models and pricing'), '计费 价格 定价 倍率 model pricing costs',
    section('list-models', 'GET /v1/models', l('用目标分组的推理密钥查看 data[].id。切换密钥后重新查询，不要把展示名称当成 ID。', 'Read data[].id using the target group’s key. Query again after switching keys; do not use display names as IDs.')),
    section('native-models', 'GET /v1beta/models', l('用 Gemini 分组的密钥查询 models[].name。拼接路径时只取 models/ 后的部分。', 'Query models[].name with a Gemini key. Use only the part after models/ in the request path.')),
    section('pricing', l('确认实付口径', 'Check your rate'), l('模型广场的目录参考价不等于分组售价。按分组、适用倍率、时段和计费单位查看；缺价不是免费。结算以使用记录为准。', 'Catalog prices are not group rates. Check the group, effective multiplier, time window and billing unit. Missing prices are not free. Check usage for settled costs.'), undefined, { '/model-plaza': l('模型广场', 'Model plaza'), '/usage': l('使用记录', 'Usage') }))
  add(clients, 'agent-setup', l('接入指南', 'Client setup'), 'agent setup IDE 终端 手机 Codex Claude Code Gemini CLI Grok Build CC Switch', section('pick-your-agent', l('选择客户端', 'Pick a client'), key))
  add(guides, 'streaming', l('流式输出与错误', 'Streaming and errors'), 'SSE error status 400 401 403 429 5xx 错误',
    section('enable-streaming', 'SSE', l('支持流式的模型可逐段返回内容。按空行分隔事件，忽略注释心跳，不要按网络包切割 JSON。', 'For streaming models split events on blank lines, ignore comment heartbeats and never parse network chunks as whole JSON events.'), { stream }),
    section('terminal-events', l('确认结束', 'Check completion'), l('Chat 检查 finish_reason 和 [DONE]，Responses 检查 response.completed，Messages 等待 message_stop。Gemini 使用 :streamGenerateContent?alt=sse，检查 finishReason。', 'Check finish_reason and [DONE] for Chat, response.completed for Responses and message_stop for Messages. Use :streamGenerateContent?alt=sse and check finishReason for Gemini.')),
    section('stream-errors', l('请求失败怎么办', 'Troubleshoot requests'), l('即使 HTTP 200，流中仍可能出现 error 或中断。不要直接重试已受理的付费任务。', 'Even after HTTP 200 a stream can fail or disconnect. Do not blindly resubmit accepted paid jobs.'), {
      '400': l('检查 JSON、模型、必填参数。', 'Check JSON, model and required fields.'),
      '401': l('核对密钥类别、请求头和有效期。', 'Check key type, header and expiry.'),
      '403': l('检查分组、IP 限制、订阅和余额。', 'Check group, IP rules, subscription and balance.'),
      '404': l('检查版本路径是否重复，以及模型权限。', 'Check version duplication and model access.'),
      '429': l('降低并发，按 Retry-After 退避。', 'Reduce concurrency and honor Retry-After.'),
      '5xx': l('记录请求 ID，确认任务状态后再重试。', 'Save the request ID and check job state before retrying.')
    }, { '/tickets': l('提交工单', 'Open a ticket') }))
  add(guides, 'tools', l('工具调用', 'Tool calls'), 'function tools 函数 网页搜索',
    section('function-tools', 'Chat · tool_calls', l('在 tools 中声明函数和参数结构。收到 tool_calls 后先校验参数和用户授权，再由客户端执行。将结果以 role=tool 和对应 tool_call_id 回传，保留上一条助手消息。', 'Declare functions and schemas in tools. Validate arguments and permission before executing tool_calls locally. Keep the assistant message and return each result with role=tool and matching tool_call_id.')),
    section('hosted-web', l('托管与独立工具', 'Hosted and standalone tools'), l('内置网页能力取决于模型和分组。独立工具单独调用，不把工具路径当模型 ID。', 'Built-in web features depend on model and group. Call standalone tools separately, not as model IDs.'), undefined, { '/docs?page=deepseek-search': 'Search', '/docs?page=deepseek-fetch': 'Fetch' }))
  add(media, 'image-generation', l('图片生成与编辑', 'Image generation and edits'), 'Images Grok 图片 生图 图像',
    section('image-request', 'POST /v1/images/generations', l('选择支持 Images 的分组和生图模型。响应按返回格式读取 data[].url 或 data[].b64_json。', 'Choose an Images group and image model. Read data[].url or data[].b64_json depending on response format.'), { model, prompt }),
    section('image-edits', 'POST /v1/images/edits', l('OpenAI 编辑使用 multipart/form-data，附 image 文件、model 和 prompt。Grok 编辑按该模型要求使用 JSON 的 image.url，不能混用文件表单。Gemini 使用原生接口。', 'For OpenAI edits send image, model and prompt as multipart/form-data. Grok edits use JSON image.url when required by the model, not the file form. Gemini uses its native API.'), undefined, { '/docs?page=nano-banana': 'Gemini', '/creative-plaza': l('创意广场', 'Creative plaza') }),
    section('image-async', l('异步与批量', 'Async and batch'), l('异步提交后保存 task_id，使用同一密钥查询任务。批量图片入口需登录并开通权限。', 'Keep the task_id and poll with the same key. Batch access requires sign-in and permission.'), { POST: '/v1/images/generations/async · /v1/images/edits/async', GET: '/v1/images/tasks/{task_id}' }, { '/docs/batch-image': l('批量生图', 'Batch images') }))
  add(media, 'nano-banana', l('Gemini 图像', 'Gemini images'), 'Nano Banana 图像 图片',
    section('nano-request', 'POST /v1beta/models/{model}:generateContent', l('使用支持图片输出的 Gemini 模型。在 contents[].parts 放入 text，编辑时一并加入 inlineData 的 mimeType 和纯 Base64 数据。', 'Choose an image-capable Gemini model. Put text in contents[].parts. For edits include inlineData with mimeType and raw Base64.'), { 'generationConfig.responseModalities': '["TEXT", "IMAGE"]' }),
    section('nano-response', l('读取结果', 'Read the image'), l('遍历 candidates[].content.parts，按 inlineData.mimeType 解码 data。只有文本或拒绝原因时不要当作图片保存。', 'Inspect candidates[].content.parts. Decode data using inlineData.mimeType. Do not save text or refusals as images.')))
  add(media, 'video-generation', l('视频任务', 'Video jobs'), 'Grok Seedance MiniMax 视频 video',
    section('video-create', 'Grok · POST /v1/videos/generations', l('选择有视频权限的分组，提交后保存 request_id。编辑和延长分别走 /v1/videos/edits 和 /v1/videos/extensions。', 'Use a video-enabled group and keep request_id. Use /v1/videos/edits or /v1/videos/extensions for edits and extensions.'), { model, prompt }),
    section('video-status', 'GET /v1/videos/{request_id}', l('用原密钥轮询，失败时查看错误。完成后按结果下载，或请求 /v1/videos/{request_id}/content。', 'Poll with the original key. Check errors on failure. On completion use the returned result or /v1/videos/{request_id}/content.')),
    section('video-seedance', l('其他任务协议', 'Other task protocols'), l('仅限支持对应协议和模型的分组。POST 创建任务，GET 在原路径后加 /{task_id} 查询，不与 Grok 的任务 ID 混用。', 'Only for supporting groups and models. POST to create; append /{task_id} and GET to poll. Do not mix IDs with Grok.'), { Seedance: '/v1/contents/generations/tasks', 'MiniMax · Compatible': '/v1/video/generations' }))
  add(account, 'key-self-service', l('查看密钥用量', 'Key usage'), 'key self service 额度',
    section('key-info-usage', 'GET /v1/usage', l('传推理密钥，查看可用的额度与用量信息。这不是控制台的全部账单。', 'Use the inference key for available quota and usage information, not a full console statement.'), undefined, { '/key-usage': l('密钥查询', 'Key lookup') }),
    section('key-info-groups', 'GET /api/v1/groups/available', l('登录后查看本人可选分组，个人倍率看 /api/v1/groups/rates。不能用推理密钥访问这两条路径。', 'List eligible groups after sign-in; check /api/v1/groups/rates for personal rates. Neither accepts inference keys.')))
  add(account, 'manage-keys', l('管理 API 密钥', 'Manage API keys'), '面板 密钥管理 个人接口密钥 team 团队 console keys',
    section('console-auth', 'GET /api/v1/user/profile', l('控制台示例从环境变量 PANEL_TOKEN 读取本人登录令牌。个人接口密钥只按账户设置中明确开放的权限使用。团队操作请由有权限的成员本人登录，不要共用个人凭证。', 'Console examples read your session token from PANEL_TOKEN. Only use personal access keys within explicitly granted permissions. For team actions sign in as an authorized member; do not share personal credentials.'), { Authorization: 'Bearer $PANEL_TOKEN' }, { '/profile': l('个人资料', 'Profile') }),
    section('console-list', 'GET /api/v1/keys', l('在密钥列表检查所属分组、状态、过期时间和限额。返回值可能包含敏感信息，不要打印到共享日志。', 'Check group, status, expiration and limits. Responses may contain sensitive values; do not print them to shared logs.'), { 'GET /api/v1/keys/{id}': l('查看本人的密钥。', 'Read your key.') }),
    section('console-create', 'POST /api/v1/keys', l('优先通过控制台创建。使用分组 ID 而非名称；创建后只保存在安全位置。', 'Prefer creating keys in the console. Use a group ID, not its name. Store the result securely.'), { name: l('密钥名称', 'Key name'), group_id: l('本人可用的分组 ID', 'An eligible group ID') }, { '/keys': l('管理密钥', 'Manage keys') }),
    section('console-update', l('轮换与删除', 'Rotate and delete'), l('新建替代密钥，切换客户端并验证，再停用旧密钥。删除不能撤销。', 'Create a replacement, switch clients, verify connectivity, then disable the old key. Deletion is permanent.'), { 'PUT /api/v1/keys/{id}': l('更新名称等属性', 'Update attributes such as name'), 'DELETE /api/v1/keys/{id}': l('删除本人密钥', 'Delete your key') }))
  add(account, 'orders', l('充值与订单', 'Payments and orders'), 'USDT 充值 支付 payment deposit',
    section('usdt', 'USDT', l('仅当购买页提供 USDT 时，先登录建单。逐项核对订单上的网络、收款地址、有效期和精确应付数量，不要取整或沿用旧地址。不要把交易哈希当到账凭证。', 'If USDT is offered, sign in and create an order. Match the network, address, expiry and exact amount shown. Do not round or reuse old addresses. A transaction hash alone does not prove credit.'), undefined, { '/purchase': l('购买', 'Purchase') }),
    section('status', l('核对到账', 'Check credit'), l('对照订单状态与余额。如未到账，先核对网络和转账状态，再通过工单提供订单号。不要重复付款或发送私钥。', 'Check the order status and balance. If missing, verify the network and transfer, then open a ticket with the order ID. Do not pay again or send private keys.'), undefined, { '/orders': l('我的订单', 'My orders'), '/tickets': l('工单', 'Tickets') }))
  add(ref, 'chat-completions', 'Chat Completions', 'OpenAI 对话 chat',
    section('chat-request', 'POST /v1/chat/completions', l('适用于支持 Chat 的分组。非流式结果在 choices[].message。', 'For Chat groups. Read non-streaming replies from choices[].message.'), { model, messages, stream }),
    section('chat-multimodal', l('多模态输入', 'Multimodal input'), l('视觉模型可将 content 改为数组，分别传 type=text 的 text 和 type=image_url 的 image_url.url。', 'For vision models use a content array with text (type=text) and image_url.url (type=image_url).')))
  add(ref, 'responses', 'Responses', 'OpenAI Codex 响应',
    section('responses-request', 'POST /v1/responses', l('使用支持 Responses 的分组。从 output[] 找到 message，再读取 content 中的 output_text。', 'Use a Responses group. Find message entries in output[] and read output_text from content.'), { model, input: l('文本或输入项数组', 'Text or input items'), stream }),
    section('responses-multimodal', l('多模态输入', 'Multimodal input'), l('在 input 消息的 content 中使用 input_text 和 input_image。这里的 image_url 是字符串。', 'Use input_text and input_image in input message content. Here image_url is a string.')))
  add(ref, 'messages', 'Anthropic Messages', 'Claude 消息',
    section('messages-request', 'POST /v1/messages', l('使用支持 Messages 的密钥和 x-api-key 请求头，读取 content[] 内的 text 块。', 'Use a Messages-enabled key in x-api-key. Read text blocks from content[].'), { model, messages, max_tokens: l('最大输出 token 数，正整数。', 'Positive output token limit.'), stream }),
    section('messages-multimodal', l('多模态输入', 'Multimodal input'), l('在 content 中添加 image 块。source.type 设为 base64，填写 media_type 和 data。', 'Add an image block to content with source.type set to base64, media_type and data.')))
  add(ref, 'gemini', l('Gemini 原生接口', 'Native Gemini'), 'Google generateContent 谷歌',
    section('gemini-generate', 'POST /v1beta/models/{model}:generateContent', l('使用 Gemini 分组，模型名放在路径里。读取 candidates[].content.parts。', 'Use a Gemini group and place the model ID in the path. Read candidates[].content.parts.'), { model, contents: l('每项包含 role 和 parts。', 'Each item has role and parts.') }),
    section('gemini-cached-contents', '/v1beta/cachedContents', l('仅在支持上下文缓存的渠道使用。POST 创建，GET 列表；按返回的资源名读取或 DELETE 删除，先确认存储费用。', 'For cache-enabled channels only. POST to create, GET to list. Read or DELETE by returned resource name. Check storage fees first.')))
  const toolGroup = l('独立工具', 'Standalone tools')
  const access = l('使用开通对应 DeepSeek 工具的分组和推理密钥。', 'Use an inference key for a group with this DeepSeek tool enabled. ')
  for (const [id, name, text, field] of [
    ['search', l('网页搜索', 'Web search'), l('JSON，非空搜索词。', 'JSON, nonempty search term.'), 'query'],
    ['fetch', l('网页抓取', 'Web fetch'), l('JSON，仅使用允许公开访问的网页地址。', 'JSON, public page URL only.'), 'url'],
    ['asr', l('语音识别', 'Speech recognition'), l('multipart/form-data，上传音频文件，如 WAV。', 'multipart/form-data, upload audio such as WAV.'), 'file'],
    ['tts', l('语音合成', 'Speech synthesis'), l('JSON，传非空文本。voice_id 取 stella 或 tide，format 取 wav 或 pcm。响应是音频。', 'JSON, nonempty text. Use stella or tide for voice_id; wav or pcm for format. The response is audio.'), 'text'],
    ['ocr', l('文档识别', 'Document recognition'), l('multipart/form-data，上传文件并指定 purpose 为 text_recognition 或 rich_layout_recognition。', 'multipart/form-data, upload a file with purpose set to text_recognition or rich_layout_recognition.'), 'file + purpose']
  ]) {
    add(toolGroup, `deepseek-${id}`, `${name} · ${id.toUpperCase()}`, `DeepSeek ${id}`,
      section(`${id}-request`, `POST /v1/tools/${id}`, access, { [field]: text }))
  }
  return pages
}
