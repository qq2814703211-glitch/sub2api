# Sub2API v0.2.28 合并冲突台账

本轮从原有未解决合并状态继续，未执行 `git merge --abort`。

`HEAD` 为 `0e1147840c2ca90cec7c7cd8d9d04f2cd399a018`，`MERGE_HEAD` 为 `aa5d53fe81509314f371d53e3b3aa6495ac88b00`。
已暂存解决方案 64/64 个文件。逐路径原始标记、上游与自建差异见 `/Users/dearglory/Global-session/linlang-20261207-183910/conflict-inputs`。

## 迁移 243

`backend/internal/repository/migrations_runner.go:178–205,275` 按完整文件名排序和查询 `schema_migrations`，校验 trim 后的内容 SHA-256。`atlas_schema_revisions` 仅用于既有账本的基线对齐（448–485）。两条 `243` 文件名保留。

PostgreSQL 18.7 实跑复现：基板升级因上游 243 排除既有 Qwen 模板而报 SQLSTATE 23514，空库按序跑完后被 925 排除 Ollama Cloud。新增 `243_channel_monitor_provider_upgrade_compat.sql` 在已应用 925 的库提前扩展 CHECK，`931_channel_monitor_provider_qwen_ollama_cloud.sql` 在 925 后统一两条 CHECK。原迁移的文件名和 SHA-256 保留。升级与空库均通过两种 provider 的真实写入和账本复读。见 `verify-243.log` 与 `verify-243-compat.log`。

## 冲突文件

| 文件 | 块数 | 处理结果 | 上游依据 |
| --- | ---: | --- | --- |
| `backend/cmd/server/VERSION` | 1 | 采用官方合并节点的 0.2.28；按卡面另提交最终 GloryCode 版本。 | `aa5d53fe8` |
| `backend/cmd/server/wire_gen.go` | 1 | 以当前 wire provider 声明重新生成。`cd backend && go generate ./cmd/server` 两次报告 wrote，退出 0，回显见 wire-generate-upstream-merge.log。 | `c6bf30817` |
| `backend/ent/channelmonitor/channelmonitor.go` | 2 | 生成文件取上游打底，按已合并源枚举运行 go generate ./ent 再生成，输出同时含 Qwen 和 Ollama Cloud。 | `110958f77` |
| `backend/ent/channelmonitorrequesttemplate/channelmonitorrequesttemplate.go` | 2 | 生成文件取上游打底，按已合并源枚举运行 go generate ./ent 再生成，模板输出同时含 Qwen 和 Ollama Cloud。 | `110958f77` |
| `backend/ent/migrate/schema.go` | 2 | 生成文件取上游打底，按真实合并后的 Ent schema 运行 go generate ./ent，保留自建实体与字段，监控 provider 含 Qwen 和 Ollama Cloud。 | `110958f77` |
| `backend/ent/schema/channel_monitor.go` | 1 | provider 源枚举同时保留 Qwen 与 Ollama Cloud，交给 Ent 生成。 | `110958f77` |
| `backend/ent/schema/channel_monitor_request_template.go` | 1 | 模板 provider 源枚举同时保留 Qwen 与 Ollama Cloud，交给 Ent 生成。 | `110958f77` |
| `backend/internal/config/config.go` | 1 | 保留 API Key 排队默认值，并加入上游 gzip 白名单默认空数组。 | `b13f7fa3c` |
| `backend/internal/domain/constants.go` | 1 | 保留 Qwen 与 Cline 常量，加入 Ollama Cloud 并保留 Composite。 | `110958f77`, `753e4c1be` |
| `backend/internal/domain/platforms_test.go` | 4 | 测试同时覆盖 Qwen 和 Ollama Cloud 平台及各自的 provider slug。 | `25af9b1dd` |
| `backend/internal/handler/admin/channel_monitor_handler.go` | 2 | 创建/编辑 provider binding 保留现有清单，加入 Ollama Cloud。 | `7590ada36` |
| `backend/internal/handler/admin/channel_monitor_template_handler.go` | 1 | 模板创建保留基线支持的厂商，添加 Ollama Cloud，并去掉已失效的上游短列表说明。 | `7590ada36` |
| `backend/internal/handler/gateway_handler.go` | 2 | 保留多 Key 路由选组及订阅绑定，单路由跟随官方调度组/平台屏蔽状态；池委派以 OpenAI 口径落 usage，并保留失败结算标记。 | `d0d143afa` |
| `backend/internal/handler/gateway_handler_chat_completions.go` | 1 | 保留多 Key 路由选组及订阅绑定，单路由跟随官方调度组/平台屏蔽状态，沿用 Gemini 会话隔离前缀。 | `d0d143afa` |
| `backend/internal/handler/gateway_handler_responses.go` | 2 | 保留多 Key 路由与选组后渠道/鉴权绑定，采用官方平台屏蔽及 Gemini 会话前缀。Responses 转发携带选中平台的 attempt 上下文，并保留 OpenAI 委派。 | `5431848d9` |
| `backend/internal/handler/gateway_helper.go` | 1 | 复用上游有界用户并发队列与无 ping 等待，WebSocket 保留基线每轮重新鉴权及先预留 API Key 并发，用户排队失败时释放 API Key 预留。 | `7e0edb310` |
| `backend/internal/handler/grok_media.go` | 1 | 先清除组合分组路由残留并绑定已解析的平台，再把含利润豁免的上下文同步到 Gin 请求。 | `9f8b77a34` |
| `backend/internal/handler/openai_chat_completions.go` | 1 | 选号使用上游可屏蔽被拒平台的 selectionCtx，保留 API Key 多分组选择、授权与渠道映射重新绑定。 | `9f8b77a34` |
| `backend/internal/handler/openai_gateway_handler.go` | 9 | 合并上游平台屏蔽选号、流式前响应关联、入站图片校验及用户排队。保留多分组绑定与 WS 每轮鉴权、目录固定和 API Key 并发预留。 | `9f8b77a34` |
| `backend/internal/server/api_contract_test.go` | 2 | 两个 API 快照保留 Qwen 并加入 Ollama Cloud 空配额。 | `25af9b1dd` |
| `backend/internal/server/routes/gateway_models_pinned_test.go` | 1 | 保留自建队列构造参数与上游 format=unknown 路由回归。 | `cc08bc0f1`, `2eb317050` |
| `backend/internal/service/account_codex_fingerprint_seed_lifecycle_test.go` | 1 | 保留基线指纹生命周期内存仓库，适配上游 AccountService 新增的计费依赖。 | `6995a6226` |
| `backend/internal/service/billing_service.go` | 3 | 保留 MiniMax M4 与 Ollama 计费调整；2.6 价格由明确价卡提供，缺价时不借用 2.5 USD 档。 | `ec333013a`, `d0d143afa`, `547c35acf` |
| `backend/internal/service/channel_monitor_checker.go` | 4 | 同时保留 OpenCode Go 和 Ollama Cloud 探活 adapter、约定字段及 replace 请求体验证。 | `7590ada36`, `bcb446061` |
| `backend/internal/service/channel_monitor_const.go` | 2 | 统一常量和非法 provider 错误提示，保留 Qwen/OpenCode Go，纳入 Ollama Cloud。 | `7590ada36` |
| `backend/internal/service/channel_monitor_template_types.go` | 1 | 模板错误提示同步既有平台和新 Ollama Cloud。 | `7590ada36` |
| `backend/internal/service/channel_monitor_validate.go` | 2 | 监控和探活验证允许清单保留 Qwen/OpenCode Go 及 Ollama Cloud。 | `7590ada36`, `e3c23b25e` |
| `backend/internal/service/channel_service_test.go` | 1 | 组合平台展开断言保持 Qwen 并新增 Ollama Cloud。 | `b868e94c1`, `25af9b1dd` |
| `backend/internal/service/composite_platform_test.go` | 1 | 组合调度匹配的具体平台同时保留 Qwen 与 Ollama Cloud。 | `25af9b1dd` |
| `backend/internal/service/gateway_request.go` | 1 | 沿用 5d5df8ba4 的 GLM 原样透传；上游新增型号的 low 直接保留。 | `bbe23f757` |
| `backend/internal/service/gateway_request_test.go` | 1 | 保留 GloryCode 透传断言，覆盖上游 5.3-flash/flashx/5.4 和 Anthropic thinking 档位。 | `bbe23f757` |
| `backend/internal/service/gateway_usage_billing.go` | 5 | 保留自建 tariff 快照、失败落账、缓存扣减与组映射，同时接入上游按扣减去重、组合池实际平台定价和托管模型 Claude 价卡防误计。 | `d0d143afa` |
| `backend/internal/service/gemini_chat_completions_compat_service.go` | 2 | 在收集 SSE 与普通 JSON 两条路径上保留图片用量观察，响应转换使用上游 Responses 结构和状态持久化。 | `a92eb2968` |
| `backend/internal/service/openai_gateway_forward.go` | 3 | 复用上游 requestView 避免重复扫描，保留自建推理档位直传、官方账号 12 小时缓存字段及 compact/预输出断流原字节重放。 | `c13b08805` |
| `backend/internal/service/openai_gateway_messages.go` | 1 | 保留带上游错误码的 Anthropic 错误信封，进入共享写出函数时标记响应已提交。 | `319ee8533` |
| `backend/internal/service/openai_gateway_response_handling.go` | 1 | 同时纳入上游终态可见产物判定与自建图像工具用量聚合，保持用量注释紧贴其函数。 | `cb7d83cd0` |
| `backend/internal/service/openai_gateway_upstream_errors.go` | 1 | Grok 超上下文长度沿官方响应码和窗口头立即返回，其他确定性错误沿现有错误写出保留 Qwen 错误码覆盖。 | `6ba762f3b` |
| `backend/internal/service/openai_gateway_usage.go` | 5 | 保留原生工具用量、定价快照、路由订阅校验与扣减结果，接入组合平台作用域/显式别名定价与上游扣费模型字段。托管模型防误计覆盖 Qwen 和 Ollama Cloud。 | `d0d143afa` |
| `backend/internal/service/openai_images.go` | 3 | 合并 unified generations 的输入校验及 URL 别名，保留编辑端点的 markup.file_id。 | `547c35acf`, `c3f1b4bc7` |
| `backend/internal/service/openai_images26_test.go` | 1 | 保留原有 GPT Image 2.6 型号并增测上游 2026-11-06 日期 SKU。 | `c3f1b4bc7` |
| `backend/internal/service/openai_images_direct.go` | 2 | 保留 Codex 2.6 原生选项，合并 unified generations，保留编辑 URL/文件引用及 multipart。 | `547c35acf`, `c3f1b4bc7` |
| `backend/internal/service/openai_images_responses.go` | 1 | 区分模型缺失与端点缺失；编辑可重投 unified generations，2.6 不降级到 Responses。 | `547c35acf`, `c3f1b4bc7` |
| `backend/internal/service/openai_upstream_client_error.go` | 1 | 保留自建 Qwen 已验证错误码和脱敏契约，合入上游 Grok 上下文长度错误响应及内部普通错误入口。 | `44ac31a89` |
| `backend/internal/service/payment_fulfillment.go` | 1 | 非 EPUSDT 已验证成功的晚到通知采用上游过期订单恢复；EPUSDT 仍独立走自建核验、认领与超时人工审核。 | `82302dbfc` |
| `backend/internal/service/platform_list_test.go` | 6 | 测试清单、兼容 OpenAI、上游账单探测、header override 与多协议角色都包含 Qwen 及 Ollama Cloud。 | `25af9b1dd`, `db19b5616` |
| `backend/internal/service/pricing_service.go` | 2 | 保留价卡查找和 2.5 fallback；2.6 的 CNY 缺价仍不回退到 2.5 USD。 | `547c35acf`, `e9481fb0c` |
| `frontend/package.json` | 3 | 保留自建前端依赖及覆盖约束；vue-i18n ^11.4.25 配套编译器 11.4.25，DOMPurify ^3.5.0。 | `6f13ef21c`, `c7af427fb` |
| `frontend/pnpm-lock.yaml` | 8 | 生成文件取上游打底，再在 worktree 用 pnpm 9.15.9 install --prefer-offline --no-frozen-lockfile 生成合并依赖；安装原始回显在 pnpm-install.log。 | `6f13ef21c`, `c7af427fb` |
| `frontend/src/api/__tests__/settings.authSourceDefaults.spec.ts` | 1 | 默认配额测试同时覆盖 Qwen 和 Ollama Cloud。 | `ea8489cd4`, `25af9b1dd` |
| `frontend/src/components/account/AccountUsageCell.vue` | 1 | 使用上游 Ollama 状态判断，避免资格提示和无数据占位重复，保留自建占位颜色。 | `e15d1b508` |
| `frontend/src/components/account/CreateAccountModal.vue` | 1 | 保留 Ollama 专属表单判断与 Qwen 独立按钮，两者均不重复出现在通用按钮列表。 | `b54f4f155` |
| `frontend/src/components/account/EditAccountModal.vue` | 1 | 同时保留 Qwen 模式提示和 Ollama credits 月额度字段。 | `ad1ead454`, `b54f4f155` |
| `frontend/src/components/account/OllamaCloudUsageCell.vue` | 1 | 接入上游 Ollama 不合格原因，保留自建无数据占位色。 | `e15d1b508` |
| `frontend/src/components/account/__tests__/CreateAccountModal.spec.ts` | 1 | 同时断言国产行含 Qwen、聚合行含 Ollama，保留 Ollama 通用按钮去重断言。 | `b54f4f155` |
| `frontend/src/components/account/__tests__/credentialsBuilder.platformCatalog.spec.ts` | 2 | 保持 Qwen 与 Ollama Cloud 的多协议和 header override 夹具。 | `25af9b1dd` |
| `frontend/src/components/admin/user/__tests__/UserPlatformQuotaModal.spec.ts` | 7 | 显式验证两种平台都存在；提交与重置数量跟随完整配额清单。 | `ea8489cd4`, `25af9b1dd` |
| `frontend/src/components/user/PlatformUsageBreakdown.vue` | 1 | 保留自建图标颜色，接入上游可键盘和移动端操作的用量提示。 | `6be2403d7` |
| `frontend/src/constants/__tests__/platforms.spec.ts` | 2 | 配额列表、可选平台 ID 和显示名同时覆盖 Qwen 与 Ollama Cloud。 | `25af9b1dd`, `110958f77` |
| `frontend/src/constants/platformCatalog.builtin.json` | 1 | 保留 Qwen 配额和目录，纳入官方 Ollama Cloud 项。 | `25af9b1dd`, `ad1ead454` |
| `frontend/src/i18n/locales/en/dashboard.ts` | 1 | 监控英文词条保留 Qwen，加入 Ollama Cloud。 | `c13b08805`, `8782a53bb` |
| `frontend/src/i18n/locales/zh/dashboard.ts` | 1 | 监控中文词条保留 Qwen，加入 Ollama Cloud。 | `c13b08805`, `8782a53bb` |
| `frontend/src/views/admin/UsersView.vue` | 3 | 同时保留自建菜单样式、上游移动端定位与滚动，提示对应后端先排序再分页。 | `6be2403d7`, `c2acc48d5` |
| `frontend/src/views/admin/__tests__/ChannelMonitorView.grok.spec.ts` | 1 | 从提供方枚举校验格子数量，同时显式断言 Qwen 和 Ollama Cloud 格子。 | `8782a53bb` |
| `frontend/src/views/user/KeysView.vue` | 3 | 保留自建 KeyUsageDialog 及其状态，CC Switch 采用上游客户端及 Codex transport 选择。 | `6d345a4ec` |
