-- 为 opencode_go 渠道监控播种一条默认探活模板。
--
-- 与 925_channel_monitor_qwen_provider_v2_defaults.sql 里的「Qwen 默认检测」同型：
-- 只补一条可直接选择的内置模板，ON CONFLICT (provider, name) DO NOTHING 保证
-- 重复部署不覆盖用户对该模板的编辑。
--
-- 路径说明：OpenCode Go 的 endpoint 自带 /v1（https://opencode.ai/zen/go/v1），
-- 探活请求落到 /zen/go/v1/chat/completions（joinURL 按完整路径段去重，
-- 与账号侧 buildOpenAIChatCompletionsURL 的拼法一致）。body 由后端 adapter 生成，
-- OpenAI Chat Completions 形状，无需这里写 body_override。
--
-- 不动 DB CHECK：925 的两个 provider CHECK 已含 opencode_go；本迁移不改约束。

INSERT INTO channel_monitor_request_templates
    (name, provider, api_mode, description, extra_headers, body_override_mode, body_override)
VALUES ('OpenCode Go 默认检测', 'opencode_go', 'chat_completions',
        'OpenCode Go（zen/go）OpenAI 兼容端点探活：POST /zen/go/v1/chat/completions，使用默认检测消息体。',
        '{}', 'off', NULL)
ON CONFLICT (provider, name) DO NOTHING;
