# V3 监控独立于 V1/V2 运行

V3 目前只是 `channel_monitor_mode` 的一个枚举值，探针执行受全局 `channel_monitor_enabled` 控制、探针身份来自 V1 的 `channel_monitors` 表、分组名单来自 V2 的 `channel_monitor_v2_config`。这导致三个独立产品被一根开关串在一起：关 V1 的探针会顺带改 V3 的行为，改 V2 的分组名单会顺带改 V3 展示哪些分组，而 V3 自己没有配置面。

决定：V3 拥有独立的配置表 `channel_monitor_v3_config`（单行 `id=1`）、独立的探针执行器，只受自己的 `enabled` 控制。V1、V2 保持原样，互不影响。首次初始化时把当前 V1/V2 实际生效的探针条目与分组配置复制一份进 V3 作为初始值。

V3 的主动探针按分组配置，不再读取统一探针。升级时，迁移 922 把原统一探针（包括加密后的密钥）复制给此前继承它的分组，保留已有独立探针，然后清空统一配置。此后修改一组不会影响其他组；只监控真实流量的分组不必配置探针。

管理客户端的 V3 保存契约已收窄为按分组提交 `group_id`、`enabled`、`probe_enabled` 与 `probe = { primary_model, interval_seconds }`，同时保留全局的 `cache_average_window_value` / `cache_average_window_unit`（兼容旧 `cache_average_window_days`）。`probe_enabled` 仅为后端兼容字段：前端不提供独立开关，随分组监控启用自动置 `true`。分组探针的 Key、Provider、Endpoint、额外模型均由服务端和该分组自身决定，前端不再要求或提交 `group_api_keys`、顶层 `probe` / `api_key`，也不再暴露勾选「主动探测」或配置分组模型的控件；取消勾选分组即不监控该组，仍保留全局均值窗与组启停。

版本选择的界面终态：系统设置里的「渠道监控」模式（`channel_monitor_mode`）是唯一版本选择器。`/admin/channels/monitor` 只展示并加载系统设置选中的那个版本（V1 / V2 / V3 三选一），页内不再有并排页签，也不读取 `?tab=`；因此旧路径 `/admin/channel-monitor-v3` 仅作为兼容重定向到 `/admin/channels/monitor`，重定向时剥掉 `tab`，不得用旧链接或 query 覆盖系统设置。无论系统选择哪个版本，「渠道监控」菜单项都不能用 `channel_monitor_enabled` 的 feature flag 过滤，以免总开关关闭时藏掉入口；V3 的四处管理接口（`/admin/channel-monitor-v3/{config,groups,probe}`）在 `registerChannelMonitorV3Routes` 里刻意没有挂 `channel_monitor_enabled` / `channel_monitor_mode` 的任何 gate。总开关关闭时 V3 页面仍只受 V3 自己的 `enabled` 控制，V1/V2 页面保持原有行为。

代价：`channel_monitor_mode` 的一个值同时承担「系统选中的展示版本」与「V1/V2 历史兼容值」，但监控页面的展示版本完全由系统设置决定，旧链接和页内页签都不能再更改它。
