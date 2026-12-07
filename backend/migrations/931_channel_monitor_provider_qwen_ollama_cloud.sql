-- On fresh installations, 925 installs its original Qwen-only additions
-- after upstream 243. Restore the provider union without altering either ledger entry.
ALTER TABLE channel_monitors
    DROP CONSTRAINT IF EXISTS channel_monitors_provider_check,
    ADD CONSTRAINT channel_monitors_provider_check CHECK (provider IN (
        'openai', 'anthropic', 'gemini', 'grok', 'antigravity', 'kimi',
        'zhipu', 'deepseek', 'minimax', 'opencode_go', 'qwen', 'ollama_cloud'
    ));

ALTER TABLE channel_monitor_request_templates
    DROP CONSTRAINT IF EXISTS channel_monitor_request_templates_provider_check,
    ADD CONSTRAINT channel_monitor_request_templates_provider_check CHECK (provider IN (
        'openai', 'anthropic', 'gemini', 'grok', 'antigravity', 'kimi',
        'zhipu', 'deepseek', 'minimax', 'opencode_go', 'qwen', 'ollama_cloud'
    ));
