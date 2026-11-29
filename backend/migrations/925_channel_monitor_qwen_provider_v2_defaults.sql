ALTER TABLE channel_monitors
    DROP CONSTRAINT IF EXISTS channel_monitors_provider_check,
    ADD CONSTRAINT channel_monitors_provider_check CHECK (provider IN
        ('openai', 'anthropic', 'gemini', 'grok', 'antigravity', 'kimi', 'zhipu', 'deepseek', 'minimax', 'opencode_go', 'qwen'));

ALTER TABLE channel_monitor_request_templates
    DROP CONSTRAINT IF EXISTS channel_monitor_request_templates_provider_check,
    ADD CONSTRAINT channel_monitor_request_templates_provider_check CHECK (provider IN
        ('openai', 'anthropic', 'gemini', 'grok', 'antigravity', 'kimi', 'zhipu', 'deepseek', 'minimax', 'opencode_go', 'qwen'));

INSERT INTO channel_monitor_request_templates
    (name, provider, api_mode, description, extra_headers, body_override_mode, body_override)
VALUES ('Qwen 默认检测', 'qwen', 'chat_completions', '百炼兼容端点探活，使用默认检测消息体。', '{}', 'off', NULL)
ON CONFLICT (provider, name) DO NOTHING;

ALTER TABLE channel_monitor_v2_config ALTER COLUMN platforms SET DEFAULT '[
  {"platform":"anthropic","enabled":true,"models":[]},
  {"platform":"openai","enabled":true,"models":[]},
  {"platform":"grok","enabled":true,"models":[]},
  {"platform":"gemini","enabled":true,"models":[]},
  {"platform":"kiro","enabled":true,"models":[]},
  {"platform":"antigravity","enabled":true,"models":[]},
  {"platform":"qwen","enabled":true,"models":[]}
]'::jsonb;

-- Match the complete, ordered factory JSON from 194 or the model seed from 197.
UPDATE channel_monitor_v2_config
SET platforms = platforms || '[{"platform":"qwen","enabled":true,"models":[]}]'::jsonb, version = version + 1, updated_at = NOW()
WHERE platforms IN ('[
  {"platform":"anthropic","enabled":true,"models":[]},
  {"platform":"openai","enabled":true,"models":[]},
  {"platform":"grok","enabled":true,"models":[]},
  {"platform":"gemini","enabled":true,"models":[]},
  {"platform":"kiro","enabled":true,"models":[]},
  {"platform":"antigravity","enabled":true,"models":[]}
]'::jsonb, '[
  {"platform":"anthropic","enabled":true,"models":["claude-opus-5","claude-opus-4-8","claude-opus-4-7","claude-opus-4-6","claude-opus-4.6","claude-opus-4-5","claude-opus-4-1","claude-opus-4","claude-fable-5","claude-sonnet-5","claude-sonnet-4-6","claude-sonnet-4.6","claude-sonnet-4-5","claude-sonnet-4.5","claude-sonnet-4","claude-haiku-4-5","claude-haiku-4.5","claude-3-7-sonnet","claude-3-5-sonnet","claude-3-5-haiku"]},
  {"platform":"openai","enabled":true,"models":["gpt-5.6-sol","gpt-5.6-terra","gpt-5.6-luna","gpt-5.6","gpt-5.5","gpt-5.4","gpt-5.4-mini","gpt-5.3-codex-spark","gpt-5.2","gpt-5.2-pro","gpt-5","gpt-4.1","gpt-4.1-mini","gpt-4.1-nano","gpt-4o","gpt-4o-mini","gpt-4-turbo","gpt-4","o3","o3-mini","o4-mini","codex-auto-review","gpt-image-2","gpt-image-1"]},
  {"platform":"grok","enabled":true,"models":["grok-4.5","grok-4.5-latest","grok-4.3","grok-4.20-multi-agent","grok-4.20-0309-reasoning","grok-4.20-0309-non-reasoning","grok-build-0.1","grok-build","grok-3-mini","grok-3-mini-fast","grok-code-fast-1","grok-code-fast"]},
  {"platform":"gemini","enabled":true,"models":["gemini-2.5-pro","gemini-2.5-flash","gemini-2.5-flash-lite","gemini-2.5-flash-image","gemini-2.0-flash","gemini-2.0-flash-lite","gemini-3-flash","gemini-3-pro-image","gemini-3.1-pro-high","gemini-3.1-pro-low","gemini-3.1-flash-lite","gemini-3.5-flash","gemini-3.5-flash-lite"]},
  {"platform":"kiro","enabled":true,"models":["claude-opus-4-8","claude-opus-4-6","claude-opus-4-5","claude-sonnet-4-5","claude-sonnet-4-6","claude-haiku-4-5"]},
  {"platform":"antigravity","enabled":true,"models":["claude-opus-4-6","claude-sonnet-4-5","claude-sonnet-4-6","gemini-2.5-pro","gemini-2.5-flash"]}
]'::jsonb);
