//go:build unit

package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// GC320 SLA 终因：用常宁/晓已复核的脱敏生产样本回放，逐条并列「旧标签语义」与
// 「纠正后终因」两列。
//
// 样本来源：/Users/dearglory/Global-session/xiao-20261224-gc320/price-audit/cases.json
// 的 sla.observed_classes（原始文件号 / 行号见 _file/_row）。这些是三个不同查询
// 时刻各自回看 24 小时的聚合行，**不可互相相加，也不可与 raw36 完整小时窗相加**；
// 本测试只用它们验证单行归因，不推算用户级命中，也不倒推生产 SLA 数值。
//
// 取证边界（晓 2026-12-24 复核）：cases.json 里 37-sla-detail.txt:3 的
// n_upst=1563 是「upstream_status_code 非空的行数」，不是「上游状态值=499」。
// 因此 1586 笔 499 只知「有上游状态列」，具体上游码未在脱敏样本里，见
// TestGC320G05Observed499AggregateStaysHonest。
//
// 旧标签语义：`status_code >= 400 AND NOT is_business_limited`（基线
// ops_repo_dashboard.go 的公式）。纠正后终因：本次 OpsSLAOutcome。
type gc320ObservedSample struct {
	name string
	// 来源与脱敏聚合量（原样照抄 cases.json，仅作证据标注，不参与断言计算）。
	file int
	row  int
	n    string
	// synthetic 标记该行不是生产观测行，而是为某一分支补的对照。
	synthetic bool

	entry OpsInsertErrorLogInput

	// 旧口径：该行在基线公式下是否计入 SLA 失败分子。
	oldCounted bool
	// 纠正后终因与是否计入。
	want         OpsSLAOutcome
	wantCounted  bool
	whyDifferent string
}

func gc320UpstreamMessage(msg string) *string { return &msg }
func gc320UpstreamStatus(status int) *int     { return &status }

// TestGC320G05ObservedSampleReplay 回放已复核的脱敏样本，断言每行的纠正后终因。
func TestGC320G05ObservedSampleReplay(t *testing.T) {
	samples := []gc320ObservedSample{
		{
			name: "provider_502_no_business_flag",
			file: 32, row: 43, n: "5524（其中 n_upst=5519 有上游状态）",
			// upstream_http / provider / 502 / is_business_limited=f
			entry: OpsInsertErrorLogInput{
				StatusCode: 502, ErrorOwner: "provider", ErrorSource: "upstream_http",
				ErrorType: "upstream_error", ErrorPhase: "upstream",
				UpstreamStatusCode: gc320UpstreamStatus(502),
			},
			oldCounted: true, want: OpsSLAOutcomeUpstreamFailure, wantCounted: true,
		},
		{
			name: "provider_502_masked_upstream_403",
			file: 37, row: 8, n: "290",
			// 上游 403 被包成客户端 502，旧标记 is_business_limited=true（受限 290）。
			entry: OpsInsertErrorLogInput{
				StatusCode: 502, ErrorOwner: "provider", ErrorSource: "upstream_http",
				ErrorType: "upstream_error", ErrorPhase: "upstream",
				IsBusinessLimited:  true,
				UpstreamStatusCode: gc320UpstreamStatus(403),
			},
			oldCounted: false, want: OpsSLAOutcomeUpstreamFailure, wantCounted: true,
			whyDifferent: "旧口径把任何 upstream_status_code=403 无条件标成业务限制而排除；归属证据（provider + 上游 403 + 无任何策略/欠费文本）只够定到上游侧失败，应计入。不能进一步细分账号鉴权或内容策略——那需要错误体文本。",
		},
		{
			name: "client_400_aggregate_without_code",
			file: 32, row: 47, n: "944（其中 n_upst=680 有上游状态）",
			// client_request / client / 400 / is_business_limited=f；聚合行无错误码/文本。
			entry: OpsInsertErrorLogInput{
				StatusCode: 400, ErrorOwner: "client",
				ErrorType: "", ErrorPhase: "request",
			},
			oldCounted: true, want: OpsSLAOutcomeUnknown, wantCounted: false,
			whyDifferent: "旧公式只因“非业务限制”就把它算成服务失败。聚合样本缺错误码与文本，无法区分用户参数错误、代理改写、真实接口故障 → 单列未知（不进分子，也不改写成成功）。",
		},
		{
			name: "client_400_with_invalid_request_code",
			file: 32, row: 47, n: "944 中带错误码者",
			entry: OpsInsertErrorLogInput{
				StatusCode: 400, ErrorOwner: "client",
				ErrorType: "invalid_request_error", ErrorCode: "invalid_request_error",
				ErrorPhase: "request", ErrorMessage: "invalid request: missing model field",
			},
			oldCounted: true, want: OpsSLAOutcomeClientRequestInvalid, wantCounted: false,
			whyDifferent: "同一个 400，一旦有错误码证据就归为用户请求参数错误，属业务拒绝，不计 SLA。",
		},
		{
			name: "client_404_without_upstream",
			file: 32, row: 53, n: "199（n_upst=0）",
			entry: OpsInsertErrorLogInput{
				StatusCode: 404, ErrorOwner: "client", ErrorPhase: "request",
				ErrorType: "not_found_error", ErrorMessage: "model not found",
			},
			oldCounted: true, want: OpsSLAOutcomeClientRequestInvalid, wantCounted: false,
			whyDifferent: "无上游状态的 404 是本站回写的路径/模型不存在，路由未出网，不计 SLA。",
		},
		{
			name: "client_403_business_limited",
			file: 32, row: 50, n: "525（n_upst=0）",
			// client_request / client / 403 / is_business_limited=t
			entry: OpsInsertErrorLogInput{
				StatusCode: 403, ErrorOwner: "client", ErrorPhase: "request",
				IsBusinessLimited: true,
			},
			oldCounted: false, want: OpsSLAOutcomeLocalPolicyDenied, wantCounted: false,
			whyDifferent: "旧口径已排除，纠正后仍是排除；只是把“业务限制”细化为本地策略拒绝，便于分布钻取。",
		},
		{
			name: "billing_403_insufficient_balance",
			file: 37, row: 85, n: "174",
			// 客户余额不足 403，旧标记已受限（正控：这批本来就没有拉低 SLA）。
			entry: OpsInsertErrorLogInput{
				StatusCode: 403, ErrorOwner: "client", ErrorType: "billing_error",
				ErrorPhase: "request", IsBusinessLimited: true,
				ErrorMessage: "insufficient account balance",
			},
			oldCounted: false, want: OpsSLAOutcomeClientBalance, wantCounted: false,
			whyDifferent: "正控：旧标记本来就排除了余额不足，纠正后按拒绝源终因归位，语义更精确但数值不变。",
		},
		{
			name: "upstream_429_provider",
			file: 38, row: 3, n: "33",
			// provider / upstream_http / 429 / rate_limit_error / bl=f
			entry: OpsInsertErrorLogInput{
				StatusCode: 429, ErrorOwner: "provider", ErrorSource: "upstream_http",
				ErrorType: "rate_limit_error", ErrorPhase: "upstream",
				UpstreamStatusCode: gc320UpstreamStatus(429),
			},
			oldCounted: true, want: OpsSLAOutcomeUpstreamCapacity, wantCounted: true,
			whyDifferent: "真实供应商限流是服务不可用，计入；用户侧限流在入口分支已按 client_rate_limited 排除（G01 有真实中间件往返用例）。",
		},
		{
			name: "gateway_502_platform",
			file: 32, row: 61, n: "3",
			entry: OpsInsertErrorLogInput{
				StatusCode: 502, ErrorOwner: "platform", ErrorSource: "gateway",
				ErrorType: "api_error", ErrorPhase: "internal",
			},
			oldCounted: true, want: OpsSLAOutcomeGatewayError, wantCounted: true,
		},
		{
			name:      "no_evidence_at_all",
			synthetic: true, n: "构造对照",
			entry: OpsInsertErrorLogInput{
				StatusCode: 502, ErrorOwner: "", ErrorType: "", ErrorPhase: "",
			},
			oldCounted: false, want: OpsSLAOutcomeUnknown, wantCounted: false,
			whyDifferent: "既无归属也无终因证据：单列未知并量化，不假设缺失等于正常。",
		},
	}

	t.Logf("%-38s %-46s %-10s %-46s %-8s", "样本", "旧标签语义", "旧计入", "纠正后终因", "新计入")
	var oldCountedN, newCountedN, unknownN, changed, production int
	for _, sample := range samples {
		if !sample.synthetic {
			production++
		}
		t.Run(sample.name, func(t *testing.T) {
			got := FinalizeOpsSLAOutcome(&sample.entry)
			require.Equal(t, sample.want, got,
				"样本 %s（文件 %d 行 %d，n=%s）：期望终因 %s；差异说明：%s",
				sample.name, sample.file, sample.row, sample.n, sample.want, sample.whyDifferent)
			require.Equal(t, sample.wantCounted, got.Counted(),
				"样本 %s 的 SLA 计入判定必须与终因一致", sample.name)
			// 终因对应的落库快照与谓词一致：计入 ⇔ sla_counted=TRUE。
			counted := got.Counted()
			sample.entry.SLACounted = &counted
			require.Equal(t, sample.wantCounted, *sample.entry.SLACounted)
		})
		if sample.oldCounted {
			oldCountedN++
		}
		if sample.wantCounted {
			newCountedN++
		}
		if sample.want == OpsSLAOutcomeUnknown {
			unknownN++
		}
		if sample.oldCounted != sample.wantCounted {
			changed++
		}
		t.Logf("%-38s %-46s %-10t %-46s %-8t %s",
			sample.name,
			gc320OldLabel(sample), sample.oldCounted,
			sample.want, sample.wantCounted, sample.whyDifferent)
	}
	t.Logf("样本计数：%d 行（生产观测 %d 行 + 构造对照 1 行），旧口径计入 %d，纠正后计入 %d，单列未知 %d，计入与否改变 %d 行",
		len(samples), production, oldCountedN, newCountedN, unknownN, changed)
	// 样本内自校验：两列都要有真实差异，否则说明没有跑在纠正后口径上。
	require.Equal(t, 4, changed,
		"计入与否必须发生变化：502/290、400/944 聚合无码、400 带 invalid_request 码、404/199 四行翻转")
	require.Equal(t, 2, unknownN,
		"两行落未知：400/944 聚合无码（生产观测）+ 无证据构造对照；1586 笔 499 不在本表，其判据见 TestGC320G05Observed499AggregateStaysHonest")
}

func gc320OldLabel(sample gc320ObservedSample) string {
	if sample.entry.IsBusinessLimited {
		return "is_business_limited=t（旧口径排除）"
	}
	return "is_business_limited=f（旧口径计入）"
}

// TestGC320G05Observed499AggregateStaysHonest 复核 37-sla-detail.txt:3 的 1586 笔
// 499：脱敏样本只给出 upstream_status_code 非空的条数（1563），没有上游码值。
//
// 断言两件事：
//  1. provider 归属 + 有上游状态列 → 真实上游失败，必须计入（不能因为 499 就排除）；
//  2. 同一份输入绝不能被打成 client_cancelled —— 状态码不是取消证据。
func TestGC320G05Observed499AggregateStaysHonest(t *testing.T) {
	// 上游状态列非空但值未脱敏：用非 nil 指针 + 无文本表达"有证据但值未知"。
	unknownUpstream := 0
	entry := OpsInsertErrorLogInput{
		StatusCode: 499, ErrorOwner: "provider", ErrorSource: "upstream_http",
		ErrorPhase: "upstream", ErrorType: "upstream_error",
		UpstreamStatusCode: &unknownUpstream, // 0 = 值未脱敏/未知
		UpstreamErrors: []*OpsUpstreamErrorEvent{
			{Stage: "upstream"},
		},
	}
	got := FinalizeOpsSLAOutcome(&entry)
	require.NotEqual(t, OpsSLAOutcomeClientCancelled, got,
		"499 本身不是取消证据；有上游状态列时不能反推明确取消")
	require.True(t, got.Counted(), "provider 归属 + 上游证据的 499 是真实上游失败，必须计入；终因=%q", got)
	require.Equal(t, OpsSLAOutcomeUpstreamFailure, got,
		"上游码未脱敏时只能定到 upstream_failure，不能编造更细的终因")
}

// TestGC320G05CancelBranches 补晓要求的三个分支：只有状态无取消证据 → 未知；
// 确认主动取消 → 排除；真实上游断流 → 计入。
func TestGC320G05CancelBranches(t *testing.T) {
	cases := []struct {
		name    string
		entry   OpsInsertErrorLogInput
		want    OpsSLAOutcome
		counted bool
	}{
		{
			name: "只有499无任何取消证据_客户端归属",
			entry: OpsInsertErrorLogInput{
				StatusCode: 499, ErrorOwner: "client", ErrorPhase: "request",
			},
			want: OpsSLAOutcomeUnknown, counted: false,
		},
		{
			name: "确认主动取消_context_canceled",
			entry: OpsInsertErrorLogInput{
				StatusCode: 499, ErrorOwner: "client", ErrorPhase: "request",
				ErrorMessage: "context canceled",
			},
			want: OpsSLAOutcomeClientCancelled, counted: false,
		},
		{
			name: "确认主动取消_显式错误码",
			entry: OpsInsertErrorLogInput{
				StatusCode: 499, ErrorOwner: "client", ErrorPhase: "request",
				ErrorCode: "CLIENT_CANCELLED",
			},
			want: OpsSLAOutcomeClientCancelled, counted: false,
		},
		{
			name: "真实上游断流_2xx带内失败",
			entry: OpsInsertErrorLogInput{
				StatusCode: 200, ErrorOwner: "provider", ErrorPhase: "upstream",
				ErrorType: "upstream_error", ErrorMessage: "upstream stream ended before completion",
				UpstreamStatusCode: gc320UpstreamStatus(502),
				UpstreamErrors:     []*OpsUpstreamErrorEvent{{Stage: "upstream", UpstreamStatusCode: 502}},
			},
			want: OpsSLAOutcomeUpstreamFailure, counted: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := FinalizeOpsSLAOutcome(&tc.entry)
			require.Equal(t, tc.want, got)
			require.Equal(t, tc.counted, got.Counted())
		})
	}
}

// TestGC320G05UnknownIsQuantifiedNotFaked 未知行既不计入分子，也不被算成业务拒绝：
// 分布与总览用两条并列谓词各自量化，互不改写。
func TestGC320G05UnknownIsQuantifiedNotFaked(t *testing.T) {
	failure := OpsSLAFailurePredicateSQL("status_code")
	unknown := OpsSLAUnknownPredicateSQL("status_code")
	biz := OpsSLABusinessLimitedPredicateSQL("status_code")
	require.NotEqual(t, failure, unknown)
	require.NotEqual(t, unknown, biz, "未知与业务限制是两列，不能互相顶替")
	require.Contains(t, unknown, "sla_outcome = 'unknown'")
	require.Contains(t, failure, "sla_counted")
	// 旧行（sla_counted IS NULL 且 sla_outcome IS NULL）不会被 unknown 谓词捞到，
	// 也不会被无证据地算成真实失败（只按可证明的 owner 兼容）。
	require.NotContains(t, unknown, "IS NULL")
	require.Contains(t, failure, "error_owner IN ('provider', 'platform')")
}
