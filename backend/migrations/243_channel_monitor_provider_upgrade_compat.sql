-- Existing GloryCode databases have already applied 925 and may contain Qwen
-- rows. Widen the checks before upstream 243 attempts to validate its list.
DO $$
BEGIN
    IF NOT EXISTS (
        SELECT 1 FROM schema_migrations
        WHERE filename = '925_channel_monitor_qwen_provider_v2_defaults.sql'
    ) THEN
        RETURN;
    END IF;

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
END $$;
