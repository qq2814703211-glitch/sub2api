//go:build integration

package handler_test

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// GC320 团队批图应用路径验收（TC15/TC16 补验）。
//
// 原 gc320_team_frozen_test.go / gc320_team_race_test.go 直接调用
// UsageBillingRepository.Reserve/Capture/ReleaseBatchImageBalance，只能证明仓储层局部行为。
// 本文件改走真实应用入口：
//   BatchImagePublicService.Submit / Cancel（service/batch_image_public.go）
//   → BatchImagePipelineProcessor.Process → 索引 → BatchImageSettlementService.Settle（capture + usage_logs）
// 全部指向隔离库上的真实仓库（repository.NewBatchImageRepository / NewUsageBillingRepository /
// NewUsageLogRepository），仅上游 provider 与账号列表用本机可控替身，不发任何外网请求。

// gc320BatchAccountRepo 提供可调度的 gemini 账号（含真实 accounts 行，usage_logs.account_id 有 FK）。
type gc320BatchAccountRepo struct {
	account service.Account
}

func (r *gc320BatchAccountRepo) GetByID(_ context.Context, id int64) (*service.Account, error) {
	if id != r.account.ID {
		return nil, service.ErrAccountNotFound
	}
	a := r.account
	return &a, nil
}

func (r *gc320BatchAccountRepo) ListSchedulableByPlatform(_ context.Context, platform string) ([]service.Account, error) {
	if r.account.Platform != platform {
		return nil, nil
	}
	return []service.Account{r.account}, nil
}

func (r *gc320BatchAccountRepo) ListSchedulableUngroupedByPlatform(ctx context.Context, platform string) ([]service.Account, error) {
	return r.ListSchedulableByPlatform(ctx, platform)
}

func (r *gc320BatchAccountRepo) ListSchedulableByGroupIDAndPlatform(ctx context.Context, _ int64, platform string) ([]service.Account, error) {
	return r.ListSchedulableByPlatform(ctx, platform)
}

// gc320BatchProvider 可切换状态的 provider 替身：不触网，记录 Submit/Cancel 调用。
type gc320BatchProvider struct {
	name     string
	state    service.BatchProviderInternalState
	result   string
	submits  int
	cancels  int
	outputNo string
}

func (p *gc320BatchProvider) Name() string { return p.name }

func (p *gc320BatchProvider) SupportsAccount(*service.Account) bool { return true }

func (p *gc320BatchProvider) Submit(_ context.Context, job *service.BatchImageJob, _ *service.Account, _ service.BatchImageInput) (*service.BatchProviderJob, error) {
	p.submits++
	return &service.BatchProviderJob{
		ProviderJobName:   "providers/gemini_api/jobs/" + job.BatchID,
		ProviderInputRef:  "files/gemini_api/" + job.BatchID + "/input.jsonl",
		ProviderOutputRef: "files/gemini_api/" + job.BatchID + "/output.jsonl",
	}, nil
}

func (p *gc320BatchProvider) Get(context.Context, *service.BatchImageJob, *service.Account) (*service.BatchProviderStatus, error) {
	return &service.BatchProviderStatus{
		RawState:          "BATCH_STATE_" + strings.ToUpper(string(p.state)),
		InternalState:     p.state,
		ProviderOutputRef: p.outputNo,
	}, nil
}

func (p *gc320BatchProvider) Cancel(context.Context, *service.BatchImageJob, *service.Account) error {
	p.cancels++
	return nil
}

func (p *gc320BatchProvider) OpenResult(context.Context, *service.BatchImageJob, *service.Account) (io.ReadCloser, string, error) {
	return io.NopCloser(strings.NewReader(p.result)), "application/jsonl", nil
}

func (p *gc320BatchProvider) Cleanup(context.Context, *service.BatchImageJob, *service.Account, service.CleanupTarget) error {
	return nil
}

// gc320BatchPricing 固定单价 0.25 USD/张（与 service 单测一致的量级）。
type gc320BatchPricing struct{ unit float64 }

func (p *gc320BatchPricing) BatchImageUnitPrice(context.Context, *service.BatchImageJob) (float64, error) {
	return p.unit, nil
}

// gc320BatchAppFixture 真实 PG 上的批图应用路径夹具。
type gc320BatchAppFixture struct {
	t        *testing.T
	db       *sql.DB
	team     *gc320TeamFixture
	owner    int64
	member   int64
	teamID   int64
	keyID    int64
	account  *gc320BatchAccountRepo
	provider *gc320BatchProvider
	public   *service.BatchImagePublicService
	pipeline *service.BatchImagePipelineProcessor
	billRepo service.UsageBillingBatchRepository
}

const gc320BatchUnitPrice = 0.25

// 两个 item：每项 1 张，hold = 0.25*0.6*2 = 0.30，estimated = 0.25*0.5*2 = 0.25。
const gc320BatchExpectedHold = 0.30

// 1 张成功图的结算价 = 目录单价 0.25 × batch_discount 0.5 = 0.125（与 job.BillableUnitPrice 同源）。
const gc320BatchActualCost = 0.125

func newGC320BatchAppFixture(t *testing.T, db *sql.DB) *gc320BatchAppFixture {
	t.Helper()
	teamFix := newGC320TeamFixtureForDB(t, db)
	owner, _ := teamFix.createUser("tc15app_owner")
	member, _ := teamFix.createUser("tc15app_member")
	require.NoError(t, teamFix.setBalance(owner, "500.00000000"))
	require.NoError(t, teamFix.setBalance(member, "500.00000000"))

	teamID := gc320TeamID(t, teamFix.do("POST", "/api/v1/teams", owner, map[string]any{"name": "TC15 App Team"}))
	dep := teamFix.do("POST", fmt.Sprintf("/api/v1/teams/%d/wallet/deposit", teamID), owner, map[string]any{
		"amount": 50, "ref_id": fmt.Sprintf("tc15app-dep-%d", time.Now().UnixNano()),
	})
	require.Equal(t, 200, dep.HTTPStatus, "message=%s", dep.Message)
	teamFix.joinTeam(t, teamID, owner, member)

	// 真实 accounts 行（usage_logs.account_id FK），再构造可控账号替身。
	var accountID int64
	require.NoError(t, db.QueryRow(
		`INSERT INTO accounts (name, platform, type, status, schedulable) VALUES ($1, 'gemini', 'api_key', 'active', TRUE) RETURNING id`,
		fmt.Sprintf("gc320-batch-acc-%d", time.Now().UnixNano()),
	).Scan(&accountID))
	account := service.Account{
		ID:          accountID,
		Platform:    service.PlatformGemini,
		Type:        service.AccountTypeAPIKey,
		Status:      service.StatusActive,
		Schedulable: true,
	}

	// 团队 Key（团队计费主体）。
	key := fmt.Sprintf("gc320batchkey%d", time.Now().UnixNano())
	var keyID int64
	require.NoError(t, db.QueryRow(
		`INSERT INTO api_keys (user_id, team_id, key, name, status) VALUES ($1, $2, $3, 'tc15app-key', 'active') RETURNING id`,
		member, teamID, key,
	).Scan(&keyID))

	cfg := &config.Config{}
	cfg.BatchImage = config.BatchImageConfig{
		Enabled:                       true,
		MaxItemsPerJobDefault:         2,
		MaxOutputImagesPerJob:         4,
		MaxOutputImagesPerItem:        2,
		MaxPromptCharsPerItem:         200,
		MaxReferenceImagesPerJob:      4,
		MaxReferenceInlineBytesPerJob: 1024 * 1024,
		DefaultResponseMimeType:       "image/png",
		DefaultImageSize:              "1K",
	}

	billRepo := repository.NewUsageBillingRepository(nil, db)
	jobRepo := repository.NewBatchImageRepository(db)
	usageLogRepo := repository.NewUsageLogRepository(nil, db)
	provider := &gc320BatchProvider{name: service.BatchImageProviderGeminiAPI, state: service.BatchProviderStateQueued}
	public := &service.BatchImagePublicService{
		Repo:             jobRepo,
		AccountRepo:      &gc320BatchAccountRepo{account: account},
		ProviderRegistry: service.NewBatchImageProviderRegistry(provider),
		Pricing:          &gc320BatchPricing{unit: gc320BatchUnitPrice},
		BillingRepo:      billRepo,
		Config:           cfg,
	}
	pipeline := &service.BatchImagePipelineProcessor{
		ProviderProcessor: &service.BatchImageProviderProcessor{
			Repo:             jobRepo,
			ProviderRegistry: service.NewBatchImageProviderRegistry(provider),
			AccountResolver:  &service.BatchImageAccountRepositoryResolver{Repo: &gc320BatchAccountRepo{account: account}},
			BillingRepo:      billRepo,
		},
		SettlementService: &service.BatchImageSettlementService{
			Repo:         jobRepo,
			BillingRepo:  billRepo,
			UsageLogRepo: usageLogRepo,
			Pricing:      &gc320BatchPricing{unit: gc320BatchUnitPrice},
			Config:       cfg,
		},
	}

	return &gc320BatchAppFixture{
		t: t, db: db, team: teamFix, owner: owner, member: member, teamID: teamID, keyID: keyID,
		account: &gc320BatchAccountRepo{account: account}, provider: provider,
		public: public, pipeline: pipeline, billRepo: billRepo,
	}
}

func (f *gc320BatchAppFixture) ownerCtx() service.BatchImageOwner {
	return service.BatchImageOwner{UserID: f.member, APIKeyID: f.keyID}
}

func (f *gc320BatchAppFixture) submitRequest() service.BatchImageSubmitRequest {
	return service.BatchImageSubmitRequest{
		Model:            "gemini-2.5-flash-image",
		Provider:         service.BatchImageProviderGeminiAPI,
		ResponseMimeType: "image/png",
		AspectRatio:      "1:1",
		ImageSize:        "1K",
		Items: []service.BatchImageSubmitItem{
			{CustomID: "cover_001", Prompt: "hero"},
			{CustomID: "cover_002", Prompt: "clean"},
		},
	}
}

func (f *gc320BatchAppFixture) teamBalance() (float64, float64) {
	f.t.Helper()
	var balance, frozen float64
	require.NoError(f.t, f.db.QueryRow(
		`SELECT balance::double precision, frozen_balance::double precision FROM teams WHERE id = $1`, f.teamID,
	).Scan(&balance, &frozen))
	return balance, frozen
}

// successLine 构造 gemini 批图成功行（inlineData 图片）。
func gc320BatchSuccessLine(customID string) string {
	return fmt.Sprintf(`{"key":%q,"response":{"candidates":[{"content":{"parts":[{"inlineData":{"data":"aGVsbG8=","mimeType":"image/png"}}]}}]}}`, customID)
}

// failLine 构造 gemini 批图失败行。
func gc320BatchFailLine(customID string) string {
	// 用不含 invalid/rate/quota 字样的消息，使 failure code 落到默认 COMMIT 可判别的 PROVIDER_ITEM_FAILED。
	return fmt.Sprintf(`{"key":%q,"error":{"code":500,"message":"upstream returned no image parts"}}`, customID)
}

// TestGC320TC15App 应用路径：团队 Key 提交批图 → 团队钱包预留(冻结) → 解散被冻结/活跃任务挡住 →
// 索引结算只按成功张数捕获（多退少补）→ 另一笔走 Cancel + provider cancelled 后全额释放。
func TestGC320TC15App(t *testing.T) {
	f := newGC320BatchAppFixture(t, newGC320TeamDB(t))
	ctx := context.Background()
	defer f.team.cleanupTeam(f.teamID)
	defer func() {
		_, _ = f.db.Exec(`DELETE FROM batch_image_jobs WHERE api_key_id = $1`, f.keyID)
	}()

	balanceBefore, frozenBefore := f.teamBalance()
	memberBefore := f.team.userBalanceFloat(f.member)
	t.Logf("PRE team=%.4f frozen=%.4f member=%.4f", balanceBefore, frozenBefore, memberBefore)

	// 1) 提交：2 项 → 团队钱包 balance -0.30、frozen +0.30，成员个人不动。
	batch, err := f.public.Submit(ctx, f.ownerCtx(), f.submitRequest(), "")
	require.NoError(t, err)
	t.Logf("SUBMIT batch=%s status=%s hold=%.4f estimated=%.4f", batch.ID, batch.Status, batch.HoldAmount, batch.EstimatedCost)
	require.InDelta(t, gc320BatchExpectedHold, batch.HoldAmount, 1e-9)

	balance, frozen := f.teamBalance()
	t.Logf("AFTER-HOLD team=%.4f frozen=%.4f member=%.4f", balance, frozen, f.team.userBalanceFloat(f.member))
	require.InDelta(t, balanceBefore-gc320BatchExpectedHold, balance, 1e-6, "团队钱包必须扣减预留额")
	require.InDelta(t, frozenBefore+gc320BatchExpectedHold, frozen, 1e-6, "团队冻结额必须增加预留额")
	require.InDelta(t, memberBefore, f.team.userBalanceFloat(f.member), 1e-6, "团队 Key 不得冻结成员个人余额")
	require.Equal(t, 1, f.provider.submits, "provider.Submit 必须由真实 Submit 路径调用一次")

	// 2) 冻结期内解散必须被拒（不得把在途冻结额退给 owner）。
	blocked := f.team.do("DELETE", fmt.Sprintf("/api/v1/teams/%d", f.teamID), f.owner, nil)
	require.Equal(t, 409, blocked.HTTPStatus, "message=%s", blocked.Message)
	require.Equal(t, "TEAM_FROZEN_BALANCE_NON_ZERO", blocked.Reason)
	var stillThere bool
	require.NoError(t, f.db.QueryRow(`SELECT deleted_at IS NULL FROM teams WHERE id = $1`, f.teamID).Scan(&stillThere))
	require.True(t, stillThere)

	// 3) 上游成功但 2 项中 1 成功 1 失败 → 索引后结算只按 1 张捕获 0.25，退回 0.05。
	f.provider.state = service.BatchProviderStateSucceeded
	f.provider.outputNo = "files/gemini_api/" + batch.ID + "/output.jsonl"
	f.provider.result = gc320BatchSuccessLine("cover_001") + "\n" + gc320BatchFailLine("cover_002") + "\n"

	res, err := f.pipeline.Process(ctx, batch.ID)
	require.NoError(t, err)
	t.Logf("PROCESS-1 requeue=%s terminal=%v", res.RequeueAfter, res.Terminal)

	var jobStatus string
	require.NoError(t, f.db.QueryRow(`SELECT status FROM batch_image_jobs WHERE batch_id = $1`, batch.ID).Scan(&jobStatus))
	require.Equal(t, service.BatchImageJobStatusSettling, jobStatus, "索引完成后必须进入 settling 等待结算")

	// 第二次 Process：settling → Settle → capture + usage_logs + completed。
	f.provider.state = service.BatchProviderStateSucceeded
	res, err = f.pipeline.Process(ctx, batch.ID)
	require.NoError(t, err)
	require.True(t, res.Terminal, "结算完成后应返回 Terminal")

	var actualCost float64
	require.NoError(t, f.db.QueryRow(`SELECT status, actual_cost::double precision FROM batch_image_jobs WHERE batch_id = $1`, batch.ID).Scan(&jobStatus, &actualCost))
	t.Logf("SETTLED status=%s actual_cost=%.4f", jobStatus, actualCost)
	require.Equal(t, service.BatchImageJobStatusCompleted, jobStatus)
	require.InDelta(t, gc320BatchActualCost, actualCost, 1e-9, "只按 1 张成功计费")

	balance, frozen = f.teamBalance()
	t.Logf("AFTER-CAPTURE team=%.4f frozen=%.4f member=%.4f", balance, frozen, f.team.userBalanceFloat(f.member))
	require.InDelta(t, balanceBefore-gc320BatchActualCost, balance, 1e-6, "捕获后净扣 0.125，多冻的 0.175 退回团队")
	require.InDelta(t, frozenBefore, frozen, 1e-6, "捕获后团队冻结额归零")
	require.InDelta(t, memberBefore, f.team.userBalanceFloat(f.member), 1e-6, "结算不得扣成员个人")

	// 真实分录：按结算 request_id + 本次 Key 读回，验证付款主体是团队 Key（api_keys.team_id）。
	var logCount int
	var logCost float64
	var logUserID, logKeyID int64
	require.NoError(t, f.db.QueryRow(
		`SELECT COUNT(*), COALESCE(MIN(actual_cost), -1)::double precision, COALESCE(MIN(user_id), -1), COALESCE(MIN(api_key_id), -1)
		   FROM usage_logs WHERE request_id = $1 AND api_key_id = $2`,
		service.BatchImageCaptureRequestID(batch.ID), f.keyID,
	).Scan(&logCount, &logCost, &logUserID, &logKeyID))
	t.Logf("USAGE_LOG count=%d cost=%.4f user=%d key=%d", logCount, logCost, logUserID, logKeyID)
	require.Equal(t, 1, logCount)
	require.InDelta(t, gc320BatchActualCost, logCost, 1e-9)
	require.Equal(t, f.member, logUserID)
	require.Equal(t, f.keyID, logKeyID)
	var keyTeamID sql.NullInt64
	require.NoError(t, f.db.QueryRow(`SELECT team_id FROM api_keys WHERE id = $1`, f.keyID).Scan(&keyTeamID))
	require.True(t, keyTeamID.Valid)
	require.Equal(t, f.teamID, keyTeamID.Int64, "付款主体必须归属该团队")

	// 4) 取消路径：提交第二笔 → Cancel 调 provider.Cancel → 上游转 cancelled → 释放冻结，团队余额全额回退。
	balanceBefore2, frozenBefore2 := f.teamBalance()
	f.provider.state = service.BatchProviderStateQueued
	f.provider.outputNo = ""
	batch2, err := f.public.Submit(ctx, f.ownerCtx(), f.submitRequest(), "")
	require.NoError(t, err)
	t.Logf("SUBMIT-2 batch=%s hold=%.4f", batch2.ID, batch2.HoldAmount)
	b1, f1 := f.teamBalance()
	t.Logf("AFTER-HOLD-2 team=%.4f frozen=%.4f", b1, f1)
	require.InDelta(t, balanceBefore2-gc320BatchExpectedHold, b1, 1e-6)
	require.InDelta(t, frozenBefore2+gc320BatchExpectedHold, f1, 1e-6)

	cancelled, err := f.public.Cancel(ctx, f.ownerCtx(), batch2.ID)
	require.NoError(t, err)
	require.Equal(t, 1, f.provider.cancels, "Cancel 必须调用 provider.Cancel")
	t.Logf("CANCEL batch=%s status=%s", cancelled.ID, cancelled.Status)

	// 上游确认 cancelled → Process 释放冻结。
	f.provider.state = service.BatchProviderStateCancelled
	res, err = f.pipeline.Process(ctx, batch2.ID)
	require.NoError(t, err)
	require.True(t, res.Terminal)

	balance2, frozen2 := f.teamBalance()
	var status2 string
	require.NoError(t, f.db.QueryRow(`SELECT status FROM batch_image_jobs WHERE batch_id = $1`, batch2.ID).Scan(&status2))
	t.Logf("AFTER-RELEASE status=%s team=%.4f frozen=%.4f", status2, balance2, frozen2)
	require.Equal(t, service.BatchImageJobStatusCancelled, status2)
	require.InDelta(t, balanceBefore2, balance2, 1e-6, "取消后团队余额必须全额回退")
	require.InDelta(t, frozenBefore2, frozen2, 1e-6, "取消后团队冻结额归零")
	require.InDelta(t, memberBefore, f.team.userBalanceFloat(f.member), 1e-6, "取消不得动成员个人余额")
}

// TestGC320TC16App 并发：团队解散 vs 在途批图结算（真实 Settle 捕获）同时发生。
// 不变量（任意交错下都成立）：
//   - 不存在「团队已解散但尚有 frozen_balance > 0」；
//   - 资金守恒：owner 最终余额 = 500 - 实际消耗（1 张成功 = 0.25），不因并发多退或少扣；
//   - 解散要么被冻结/活跃任务挡住（409），要么在冻结归零后成功（200）。
func TestGC320TC16App(t *testing.T) {
	for round := 0; round < 4; round++ {
		f := newGC320BatchAppFixture(t, newGC320TeamDB(t))
		ctx := context.Background()
		t.Logf("round=%d team=%d key=%d", round, f.teamID, f.keyID)

		batch, err := f.public.Submit(ctx, f.ownerCtx(), f.submitRequest(), "")
		require.NoError(t, err, "round=%d hold must succeed before the race", round)

		// 冻结期内的解散必须先被拒（前置不变量，非并发）。
		pre := f.team.do("DELETE", fmt.Sprintf("/api/v1/teams/%d", f.teamID), f.owner, nil)
		require.Equal(t, 409, pre.HTTPStatus, "round=%d wet dissolve must be blocked while frozen", round)
		require.Equal(t, "TEAM_FROZEN_BALANCE_NON_ZERO", pre.Reason)

		// 先把任务推进到 settling（索引完成、冻结仍在），再让结算捕获与解散并发。
		f.provider.state = service.BatchProviderStateSucceeded
		f.provider.outputNo = "files/gemini_api/" + batch.ID + "/output.jsonl"
		f.provider.result = gc320BatchSuccessLine("cover_001") + "\n" + gc320BatchFailLine("cover_002") + "\n"
		_, err = f.pipeline.Process(ctx, batch.ID)
		require.NoError(t, err)
		var st string
		require.NoError(t, f.db.QueryRow(`SELECT status FROM batch_image_jobs WHERE batch_id = $1`, batch.ID).Scan(&st))
		require.Equal(t, service.BatchImageJobStatusSettling, st, "round=%d job must be settling before race", round)

		var wg sync.WaitGroup
		wg.Add(2)
		var settleErr error
		var dissolve gc320Resp
		go func() {
			defer wg.Done()
			_, settleErr = f.pipeline.SettlementService.Settle(ctx, batch.ID)
		}()
		go func() {
			defer wg.Done()
			dissolve = f.team.do("DELETE", fmt.Sprintf("/api/v1/teams/%d", f.teamID), f.owner, nil)
		}()
		wg.Wait()
		require.NoError(t, settleErr, "round=%d settle must succeed exactly once", round)

		balance, frozen := f.teamBalance()
		var deleted bool
		require.NoError(t, f.db.QueryRow(`SELECT deleted_at IS NOT NULL FROM teams WHERE id = $1`, f.teamID).Scan(&deleted))
		var actualCost float64
		require.NoError(t, f.db.QueryRow(`SELECT actual_cost::double precision FROM batch_image_jobs WHERE batch_id = $1`, batch.ID).Scan(&actualCost))
		ownerBal := f.team.userBalanceFloat(f.owner)

		t.Logf("round=%d dissolve=%d deleted=%v balance=%.4f frozen=%.4f actual=%.4f owner=%.4f",
			round, dissolve.HTTPStatus, deleted, balance, frozen, actualCost, ownerBal)

		require.Zero(t, frozen, "round=%d no frozen balance may survive (deleted=%v)", round, deleted)
		require.InDelta(t, gc320BatchActualCost, actualCost, 1e-9)
		require.Contains(t, []int{200, 409}, dissolve.HTTPStatus,
			"round=%d dissolve must be either admitted (200) or blocked (409), got %d", round, dissolve.HTTPStatus)
		// 资金守恒：owner 起始 450（500 存入 50 到团队）+ 团队余额 = 500 - 0.125 = 499.875。
		// 解散若成功会把团队余额退给 owner 且团队余额归零；两者之和必须恒等于 499.875，绝不因并发多退或少扣。
		require.InDelta(t, 500-gc320BatchActualCost, ownerBal+balance, 1e-6,
			"round=%d owner+team conservative total must be 499.875 (dissolve=%d)", round, dissolve.HTTPStatus)
		if dissolve.HTTPStatus == 409 {
			require.Equal(t, "TEAM_FROZEN_BALANCE_NON_ZERO", dissolve.Reason)
			require.False(t, deleted)
			// 409 说明解散没动余额；结算净扣 0.125 ⇒ 团队侧应剩 49.875，owner 仍 450。
			require.InDelta(t, 50-gc320BatchActualCost, balance, 1e-6)
			require.InDelta(t, 450, ownerBal, 1e-6)
		} else {
			require.True(t, deleted)
			// 200 说明解散已把余额退给 owner：团队侧 0。
			require.Zero(t, balance)
		}

		f.team.cleanupTeam(f.teamID)
		_, _ = f.db.Exec(`DELETE FROM batch_image_jobs WHERE api_key_id = $1`, f.keyID)
	}
}
