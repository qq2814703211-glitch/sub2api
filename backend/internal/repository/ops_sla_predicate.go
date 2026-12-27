package repository

import (
	"strconv"

	"github.com/Wei-Shaw/sub2api/internal/service"
)

// 本文件是 SLA 判定在仓储层的唯一入口。总览、趋势、错误分布、预聚合与指标收集器
// 全部经由这些函数生成谓词，避免各处复制 SQL 造成口径漂移。
//
// 口径定义与终因枚举在 service 包（见 OpsSLAOutcome / OpsSLAFailurePredicateSQL），
// 这里只负责把仓储里实际的状态列名绑上去。

// opsSLAErrorFailurePredicate 返回原始表（ops_error_logs）的 SLA 失败分子谓词。
// 状态列用 status_code（客户端实际收到的 HTTP 码）。
func opsSLAErrorFailurePredicate() string {
	return service.OpsSLAFailurePredicateSQL("status_code")
}

// opsSLAErrorUnknownPredicate 返回原始表的“归属不足”谓词，用于单独量化未知。
func opsSLAErrorUnknownPredicate() string {
	return service.OpsSLAUnknownPredicateSQL("status_code")
}

// opsSLABusinessLimitedPredicate 返回原始表的业务限制谓词（展示口径，与 SLA 并列）。
func opsSLABusinessLimitedPredicate() string {
	return service.OpsSLABusinessLimitedPredicateSQL("status_code")
}

// opsSLAPreaggFailurePredicate 返回预聚合 CTE 的 SLA 失败分子谓词。
// 预聚合里的 client_status_code 是客户端实际收到的状态码，语义与 status_code 一致。
func opsSLAPreaggFailurePredicate() string {
	return service.OpsSLAFailurePredicateSQL("client_status_code")
}

// opsSLAOutcomeVersion 是当前构建聚合桶时使用的终因口径版本。
func opsSLAOutcomeVersion() int {
	return service.OpsSLAOutcomeVersion
}

// opsSLAOutcomeVersionLiteral 把口径版本写成 SQL 字面量（聚合语句里作为桶的版本列）。
func opsSLAOutcomeVersionLiteral() string {
	return strconv.Itoa(service.OpsSLAOutcomeVersion)
}

// opsSLAPreaggTerminalPredicate 返回预聚合 CTE 行是否为逻辑请求终态的谓词。
// 与总览/趋势/分布/收集器共用同一段 SQL（service.OpsSLAErrorTerminalPredicateSQL），
// 判定不依赖查询窗口或本次聚合的小时桶，只依赖行所在 UTC 小时的关联带。
func opsSLAPreaggTerminalPredicate(alias string) string {
	return service.OpsSLAErrorTerminalPredicateSQL(alias)
}

// opsSLAPreaggUnknownPredicate 返回预聚合 CTE 的“归属不足”谓词。
func opsSLAPreaggUnknownPredicate() string {
	return service.OpsSLAUnknownPredicateSQL("client_status_code")
}
