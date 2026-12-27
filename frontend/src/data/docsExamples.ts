import type { Examples } from './apiDocs'
import type { DocsUrls } from '@/utils/docsUrl'

// Static payload templates only. No user-supplied strings or credentials are interpolated.
function request(url: string, body?: object, auth: 'bearer' | 'messages' | 'gemini' | 'panel' = 'bearer'): Examples {
  const token = auth === 'panel' ? 'PANEL_TOKEN' : 'API_KEY'
  const header = auth === 'messages' ? 'x-api-key' : auth === 'gemini' ? 'x-goog-api-key' : 'Authorization'
  const prefix = header === 'Authorization' ? 'Bearer ' : ''
  const headers: Record<string, string> = {}
  if (body) headers['Content-Type'] = 'application/json'
  if (auth === 'messages') headers['anthropic-version'] = '2023-06-01'
  const json = JSON.stringify(body || {})
  const curlBody = json.replace('"$MODEL_ID"', `'"\\"\${MODEL_ID:?}\\""'`)
  const curl = [`curl -sS "${url.replace('$MODEL_ID', '${MODEL_ID:?}')}"`,
    `-H "${header}: ${prefix}\${${token}:?}"`,
    ...Object.entries(headers).map(([key, value]) => `-H '${key}: ${value}'`),
    ...(body ? [`--data '${curlBody}'`] : [])].join(' \\\n  ')
  const python = [
    'import json, os, urllib.request',
    `url = ${JSON.stringify(url)}${url.includes('$MODEL_ID') ? '.replace("$MODEL_ID", os.environ["MODEL_ID"])' : ''}`,
    `headers = ${JSON.stringify(headers)}`,
    `headers["${header}"] = "${prefix}" + os.environ["${token}"]`,
    ...(body ? [`payload = json.loads('${json}')`, ...(json.includes('$MODEL_ID') ? ['payload["model"] = os.environ["MODEL_ID"]'] : [])] : []),
    `req = urllib.request.Request(url, headers=headers${body ? ', data=json.dumps(payload).encode()' : ''})`,
    'with urllib.request.urlopen(req) as r:',
    '    print(r.read().decode())'
  ].join('\n')
  const node = [
    `const url = ${JSON.stringify(url)}${url.includes('$MODEL_ID') ? '.replace("$MODEL_ID", process.env.MODEL_ID)' : ''}`,
    `const headers = ${JSON.stringify(headers)}`,
    `headers["${header}"] = "${prefix}" + process.env.${token}`,
    ...(body ? [`const payload = ${json.replace('"$MODEL_ID"', 'process.env.MODEL_ID')}`] : []),
    `fetch(url, { headers${body ? ', method: "POST", body: JSON.stringify(payload)' : ''} })`,
    '  .then(async r => console.log(r.status, await r.text()))'
  ].join('\n')
  return { cURL: curl, Python: python, 'Node.js': node }
}

export function docsExamples({ v1, beta, panel }: DocsUrls): Record<string, Examples> {
  const model = '$MODEL_ID'
  const messages = [{ role: 'user', content: 'Hello' }]
  const chat = request(`${v1}/chat/completions`, { model, messages })
  const models = request(`${v1}/models`)
  const contents = [{ role: 'user', parts: [{ text: 'Hello' }] }]
  const generate = `${beta}/models/$MODEL_ID:generateContent`
  const prompt = 'A mountain lake at dawn'
  const tools = `${v1}/tools`
  const toolCurl = (tool: string, args: string) => ({
    cURL: `curl -sS "${tools}/${tool}" \\\n  -H "Authorization: Bearer \${API_KEY:?}" \\\n  ${args}`
  })
  return {
    'before-you-start': models, 'first-request': chat, 'list-models': models,
    'native-models': request(`${beta}/models`, undefined, 'gemini'),
    'key-info-usage': request(`${v1}/usage`),
    'console-auth': request(`${panel}/user/profile`, undefined, 'panel'),
    'key-info-groups': request(`${panel}/groups/available`, undefined, 'panel'),
    'chat-request': chat,
    'responses-request': request(`${v1}/responses`, { model, input: 'Hello' }),
    'messages-request': request(`${v1}/messages`, { model, max_tokens: 128, messages }, 'messages'),
    'gemini-generate': request(generate, { contents }, 'gemini'),
    'enable-streaming': { cURL: request(`${v1}/chat/completions`, { model, messages, stream: true }).cURL.replace('curl ', 'curl -N ') },
    'image-request': request(`${v1}/images/generations`, { model, prompt }),
    'image-edits': { cURL: `curl -sS "${v1}/images/edits" \\\n  -H "Authorization: Bearer \${API_KEY:?}" \\\n  -F "model=\${MODEL_ID:?}" -F 'prompt=Make it winter' -F 'image=@input.png'` },
    'nano-request': request(generate, { contents: [{ parts: [{ text: `Draw ${prompt}` }] }], generationConfig: { responseModalities: ['TEXT', 'IMAGE'] } }, 'gemini'),
    'video-create': request(`${v1}/videos/generations`, { model, prompt }),
    'video-status': { cURL: `curl -sS "${v1}/videos/\${REQUEST_ID:?}" -H "Authorization: Bearer \${API_KEY:?}"` },
    'search-request': request(`${tools}/search`, { query: 'solar eclipse' }),
    'fetch-request': toolCurl('fetch', `-H 'Content-Type: application/json' --data "{\\"url\\":\\"\${PUBLIC_URL:?}\\"}"`),
    'asr-request': toolCurl('asr', "-F 'file=@speech.wav'"),
    'ocr-request': toolCurl('ocr', "-F 'file=@scan.png' -F 'purpose=text_recognition'"),
    'tts-request': toolCurl('tts', `-H 'Content-Type: application/json' --data '{"text":"Hello","format":"wav","voice_id":"tide"}' -o speech.wav`)
  }
}
