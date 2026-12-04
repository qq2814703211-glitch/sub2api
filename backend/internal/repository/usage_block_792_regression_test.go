//go:build integration

package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	mw "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

// 本文件固化第八轮复审（评论 792 / 793）的唯一一条阻断：**跨时区发布后的在途读**。
//
// 缺陷形态（`key_usage_daily_read_repo.go:257`、`:406`、`key_model_daily_rollup_repo.go:488`）：
// snapshot.usable 只比较 state.timezone_name 与请求时区 $6，没有确认它同时等于读节点的
// 分日时区 $4。于是：
//
//	读节点 Go 时区 UTC、DB 会话 TimeZone=UTC，请求 ?timezone=Asia/Shanghai
//	一条 2026-11-29 20:00:00+00 的用量在 UTC 日历属于 11-29（慢路径就是这么归的）
//	另一个节点以 Asia/Shanghai 回填并发布 → 它被写进 day=2026-11-30 的桶
//	在途请求 $6 与新的 state 时区相等 → usable=true → 读到 11-30 的桶
//	→ 该请求返回 11 月 30 日 1 次，而原查询、发布前请求、发布后新请求都是 11 月 29 日 1 次
//
// 修法：usable 判据里再加一项 state.timezone_name = $4（读节点分日时区），三者相等
// 才允许读桶。三处同构，本文件对三处分别给出行为回归。
//
// 另一个方向也有正控：state 时区 = 读节点 = 请求时区时，必须仍然读桶（用可识别的
// 大数 71 标记桶，而不是只断言数值相等）——否则「快路径被静默关闭」会表现为全绿。
//
// 时序由闸门控制：只在目标 SQL 送往数据库前暂停，不替换 SQL、不改结果。写入节点是
// 独立的子进程（`USAGE_CROSS_ZONE_WRITER=1`），因为 timezone.Init 是进程级全局状态，
// 同一进程里换不掉。
//
// 脚手架的三条硬要求（评论 835 退回的根因，全部在这一层，不在生产代码）：
//
//  1. 子进程必须连父进程那个库。父进程把 integrationDSN / integrationRedisAddr 经
//     `SUB2API_TEST_POSTGRES_DSN_CHILD` / `SUB2API_TEST_REDIS_ADDR_CHILD` 传下去，
//     TestMain 优先采用它且不再起 Testcontainers（见 integration_harness_test.go）。
//  2. 父子两边的库标识必须相等，否则显式失败并打印两边的 db / 地址 / 端口。没有这道
//     自证，默认 Testcontainers 路径下子进程会另起一个库，「父进程回读 UTC」这种
//     假红（或另一个方向的假绿）就无法与真实缺陷区分。
//  3. 失败出口必须放开闸门。断言失败走 t.Fatalf 时测试体里那句 close 不会执行，
//     处理器挂住会让 httptest.Server.Close 无限等待 —— 这正是评论 835 里
//     「Close 卡住、整个测试超时」的形态。
//
// 反向控制的错库来源按环境分档（评论 895 第 11 轮设计）：
//
//   - 默认 Testcontainers 路径：实例归本套件所有，建一个唯一名库并用**真实写入子进程**
//     连进去发布。建前断言同名库不存在，cleanup 只 DROP 这一个名字。
//   - 显式 DSN 路径：调用方只保证一个专库，不建库、不借库、不要任何额外授权，改用
//     「真实连接读到的父库标识 + 合成异库名」，日志明写不是真实跨库。

// crossZoneChildIdentityMarker 是子进程回报「我连的是哪个库」的行前缀。
const crossZoneChildIdentityMarker = "CROSSZONE_CHILD_DB_ID="

// crossZoneChildRollupTablesMarker 是子进程回报「这个库里有没有汇总表」的行前缀。
//
// 反向控制要证明的是「子进程连的不是父进程那个库」。默认路径下这条由真实写入子进程
// 的库标识 + 新建的唯一库承担（写进另一个库这件事本身可观测）；显式 DSN 路径下由
// 合成 identity 承担。identity-only 探针仍保留，供正控读取同一库的 catalog 作为对照：
// 父进程库里那份表是迁移建的、一定在，探针必须报 true，否则「探针永远连不上」会让
// 整套自证看起来是绿的。
const crossZoneChildRollupTablesMarker = "CROSSZONE_CHILD_HAS_ROLLUP_TABLES="

// crossZoneRollupTableProbeSQL 是 catalog 自证用的探针，父子两侧共用同一条语句。
const crossZoneRollupTableProbeSQL = `SELECT to_regclass('public.usage_key_daily_state') IS NOT NULL`

// crossZoneDBIdentitySQL 是「这个进程连的是哪个库」的可比较标识。
//
// 三项一起才能区分两种走错库的形态：current_database 区分「同实例不同库」，
// 地址 + 端口区分「同名库不同实例」。Unix socket 连接时 inet_server_addr()
// 为 NULL，此时地址项为空串，仍由 current_database 与端口兜住。
const crossZoneDBIdentitySQL = `SELECT current_database() || '|' ||
	COALESCE(inet_server_addr()::text, '') || '|' ||
	COALESCE(inet_server_port(), 0)::text`

// crossZoneDBID 是库标识的三个分量，失败时逐项打印，而不是只说「不相等」。
type crossZoneDBID struct {
	database string
	addr     string
	port     string
}

func (id crossZoneDBID) String() string {
	return fmt.Sprintf("db=%s addr=%s port=%s", id.database, id.addr, id.port)
}

// wire 是跨进程传输用的规范形式，必须与 crossZoneDBIdentitySQL 的分隔符一致。
func (id crossZoneDBID) wire() string {
	return id.database + "|" + id.addr + "|" + id.port
}

func crossZoneDBIdentity(ctx context.Context, db *sql.DB) (crossZoneDBID, error) {
	var raw string
	if err := db.QueryRowContext(ctx, crossZoneDBIdentitySQL).Scan(&raw); err != nil {
		return crossZoneDBID{}, err
	}
	return parseCrossZoneDBID(raw)
}

func parseCrossZoneDBID(raw string) (crossZoneDBID, error) {
	parts := strings.SplitN(raw, "|", 3)
	if len(parts) != 3 {
		return crossZoneDBID{}, fmt.Errorf("库标识格式不对：%q", raw)
	}
	return crossZoneDBID{database: parts[0], addr: parts[1], port: parts[2]}, nil
}

// compareCrossZoneDBIdentity 是库标识的比较逻辑，抽成纯函数便于直接测「同名库、不同实例」。
//
// 三个分量缺一不可：只比 database 会漏掉「两个实例上各有一个 sub2api_test」，
// 那正是多人同时跑集成测试时最容易撞的形态。
func compareCrossZoneDBIdentity(parent, child crossZoneDBID) error {
	if parent == child {
		return nil
	}
	return fmt.Errorf("写入子进程连的不是父进程的库，跨时区发布对它不可见："+
		"parent(%s) child(%s)", parent, child)
}

// sameDatabase 判定子进程与父进程连的是不是同一个库。
//
// 这是「回归真的在跨时区发布上跑」的唯一凭据：两边不同库时，子进程的发布对父进程
// 完全不可见，父进程回读到的是自己那个库迁移默认的 UTC。
func sameDatabase(ctx context.Context, child crossZoneDBID) error {
	parent, err := crossZoneDBIdentity(ctx, integrationDB)
	if err != nil {
		return fmt.Errorf("读取父进程库标识: %w", err)
	}
	return compareCrossZoneDBIdentity(parent, child)
}

// TestUsageCrossZoneWriter 是子进程入口：以 Asia/Shanghai 重建并发布两张汇总表。
//
// 它跑的是正式实现（NewUsageKeyDailyRollupRepository / NewUsageKeyModelDailyRollupRepository），
// 不做任何手工写桶或手改 state —— 发布路径上的 timezone_name 必须由 publish 自己写成
// Asia/Shanghai，这正是被验证的那一段。
//
// 它连哪个库由父进程通过 SUB2API_TEST_POSTGRES_DSN_CHILD / SUB2API_TEST_REDIS_ADDR_CHILD
// 指定（见 integration_harness_test.go 的 TestMain）：默认 Testcontainers 路径下父进程
// 的容器 DSN 就是这么传下来的，子进程不得再自起一套。
func TestUsageCrossZoneWriter(t *testing.T) {
	if os.Getenv("USAGE_CROSS_ZONE_WRITER") != "1" {
		t.Skip("child process only")
	}
	require.NoError(t, timezone.Init("Asia/Shanghai"))
	ctx := context.Background()

	id, err := crossZoneDBIdentity(ctx, integrationDB)
	require.NoError(t, err, "读取子进程自己的库标识")
	t.Logf("写入节点连的库：%s（dsn=%s）", id, scrubDSN(integrationDSN))

	if _, err := NewUsageKeyDailyRollupRepository(integrationDB).BackfillAll(ctx, 1); err != nil {
		t.Fatalf("daily backfill: %v", err)
	}
	if _, err := NewUsageKeyModelDailyRollupRepository(integrationDB).BackfillAll(ctx, 1); err != nil {
		t.Fatalf("model backfill: %v", err)
	}

	// 回填提交之后再报一次标识：父进程据此判定「写进桶的那个库」是不是它自己那个。
	fmt.Printf("%s%s\n", crossZoneChildIdentityMarker, id.wire())
}

// scrubDSN 去掉口令，只留「主机/库」用于证据。
func scrubDSN(dsn string) string {
	if u, err := url.Parse(dsn); err == nil && u.Host != "" {
		u.User = nil
		return u.String()
	}
	return "(non-url dsn)"
}

// crossZoneWriterRun 起子进程跑一次 Shanghai 节点的正式回填，返回子进程报告的库标识。
//
// 不对 t 做任何断言：反向控制（TestUsageCrossZoneWriterRejectsForeignDatabase）要直接
// 检查它面对「连错库」时的行为。
func crossZoneWriterRun(ctx context.Context, dsn, redisAddr string) (crossZoneDBID, string, error) {
	bin, err := os.Executable()
	if err != nil {
		return crossZoneDBID{}, "", err
	}
	w := exec.CommandContext(ctx, bin, "-test.run=^TestUsageCrossZoneWriter$", "-test.v")
	w.Env = append(os.Environ(),
		"USAGE_CROSS_ZONE_WRITER=1",
		"SUB2API_TEST_POSTGRES_DSN_CHILD="+dsn,
		"SUB2API_TEST_REDIS_ADDR_CHILD="+redisAddr,
	)
	out, runErr := w.CombinedOutput()
	text := string(out)
	if runErr != nil {
		return crossZoneDBID{}, text, fmt.Errorf("写入节点子进程失败: %w", runErr)
	}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, crossZoneChildIdentityMarker) {
			continue
		}
		id, err := parseCrossZoneDBID(strings.TrimPrefix(line, crossZoneChildIdentityMarker))
		if err != nil {
			return crossZoneDBID{}, text, err
		}
		return id, text, nil
	}
	return crossZoneDBID{}, text, fmt.Errorf("子进程没有报告库标识（%s）", crossZoneChildIdentityMarker)
}

// runCrossZoneWriter 起子进程跑一次 Shanghai 节点的正式回填，并回读 state 时区。
//
// 回读是必需的：如果发布没有把 timezone_name 写成 Asia/Shanghai，那么「在途读错日」
// 这个反例根本不会被触发，测试会假绿。
func runCrossZoneWriter(t *testing.T, ctx context.Context) {
	t.Helper()
	child, out, err := crossZoneWriterRun(ctx, integrationDSN, integrationRedisAddr)
	require.NoError(t, err, "写入节点子进程失败：\n%s", out)
	require.NoError(t, sameDatabase(ctx, child), "子进程输出：\n%s", out)
	// 通过路径也把两边的库标识留在日志里：没有这一行，「父子同库」只能靠
	// sameDatabase 没报错来间接推断，复核者无法从原始输出里核对。
	t.Logf("写入子进程与读节点同库：%s", child)

	for _, table := range []string{"usage_key_daily_state", "usage_key_model_daily_state"} {
		var zone string
		require.NoError(t, integrationDB.QueryRowContext(ctx,
			`SELECT timezone_name FROM `+table+` WHERE id = 1`).Scan(&zone))
		require.Equal(t, "Asia/Shanghai", zone,
			"%s 必须被发布节点写成 Asia/Shanghai（否则本用例测不到跨时区发布）", table)
	}
}

// TestUsageCrossZoneWriterRejectsForeignDatabase 是自证的反向控制。
//
// 没有这条，`sameDatabase` 可能永远返回 nil（例如两边都不是真实连接），整套回归就
// 会在「父子各自一个库」的情况下继续假绿 —— 评论 835 的 `actual: UTC` 正是这么来的。
//
// 错库的来源按环境分档（评论 895），因为显式 DSN 的契约只保证**一个**专库：
//
//   - 默认 Testcontainers 路径：实例由本套件自己拉起，于是新建一个唯一名的第二个库
//     `sub2api_cross_zone_<pid>_<rand>`，让**真实写入子进程**连进去发布。建库前先断言
//     同名库不存在；cleanup 只 DROP 这一个名字，**不得**用 `DROP DATABASE IF EXISTS`
//     去碰别的库；用例前后各取一次 `pg_database` 全集，证明库集合只多了这一个。
//   - 显式 DSN 路径：调用方只保证一个专库，也不该被迫扩大授权（评论 895 前一轮的
//     反例：只撤第二个库的 CONNECT 就 `sql: no rows in result set`）。于是不建库、
//     不借库、不要求任何额外权限，反向控制改为「真实连接读父库标识 + 合成一个异库名」，
//     日志明写这不是真实跨库验证。
//
// 两条路径都断言：sameDatabase 报错且报文同时含两边库名；父进程两张 state 表仍是
// 父进程自己写的 UTC —— 子进程的发布对它不可见。
//
// 注意：父进程的 state 必须**先**被显式置成 UTC。迁移 `918:51` 的默认值是
// Asia/Shanghai，空库直接断言「仍是 UTC」会在第一步就红 —— 那是夹具写错，不是缺陷。
func TestUsageCrossZoneWriterRejectsForeignDatabase(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	parent, err := crossZoneDBIdentity(ctx, integrationDB)
	require.NoError(t, err)

	// 父进程的 state 置成 UTC（读节点口径），两个表都要：只改一张的话，
	// 「子进程写进另一个库」与「另一张表本来就没动」会混在一起。
	today := localDayString(t, service.GroupUsageTodayStart(time.Now()))
	markRollupsUsable(t, today, today)
	require.Equal(t, "UTC", stateTimezone(t, "usage_key_daily_state"))
	require.Equal(t, "UTC", stateTimezone(t, "usage_key_model_daily_state"))

	if integrationSelfProvisioned {
		crossZoneRealForeignDatabaseControl(t, ctx, parent)
	} else {
		crossZoneSyntheticForeignIdentityControl(t, ctx, parent)
	}

	// 不管走哪一档，父进程这边必须一个字都没变。
	require.Equal(t, "UTC", stateTimezone(t, "usage_key_daily_state"),
		"子进程写的是另一个库，父进程的 state 必须仍是父进程写的 UTC")
	require.Equal(t, "UTC", stateTimezone(t, "usage_key_model_daily_state"))
}

// crossZoneRealForeignDatabaseControl 在**本套件自己拉起的实例**上做真实跨库对照。
//
// 库名唯一（pid + 随机后缀），建前断言不存在，cleanup 只删这一个；因此调用方预置的
// 任何同名库、以及实例上任何别的库都不会被本用例碰到。
func crossZoneRealForeignDatabaseControl(t *testing.T, ctx context.Context, parent crossZoneDBID) {
	t.Helper()

	databasesBefore, err := crossZoneDatabaseNames(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, databasesBefore)

	foreignName := crossZoneCreateForeignDatabase(t, ctx)

	foreignDSN, err := crossZoneDSNWithDatabase(integrationDSN, foreignName)
	require.NoError(t, err)
	child, out, err := crossZoneWriterRun(ctx, foreignDSN, integrationRedisAddr)
	require.NoError(t, err, "写入子进程应当能连上本用例自己建的第二个库：\n%s", out)
	require.Equal(t, foreignName, child.database,
		"子进程应当连到本用例新建的库 %s，实际 %s", foreignName, child)
	require.NotEqual(t, parent.database, child.database,
		"子进程的库名必须与父进程不同，否则这个反向控制什么也没测到")
	t.Logf("反向控制使用本用例新建的唯一库：%s（父进程 %s）", child, parent)

	// 子进程跑的是正式 BackfillAll，它在**那个**库里发布并把 timezone_name 写成
	// Asia/Shanghai。回读这一条，反向控制就从「连上了另一个库」变成「真的写进了
	// 另一个库」—— 父进程那边仍是 UTC，两边的差异是可见的后果，不是推断。
	foreignState := crossZoneStateTimezone(t, ctx, foreignDSN, "usage_key_daily_state")
	require.Equal(t, "Asia/Shanghai", foreignState,
		"子进程的发布必须落在它自己那个库（%s）里", foreignName)
	require.Equal(t, "UTC", stateTimezone(t, "usage_key_daily_state"),
		"父进程的 state 不能被另一个库里的发布改到")
	t.Logf("发布落点自证：子进程库 %s 的 state.timezone_name=%s，父进程仍为 UTC",
		foreignName, foreignState)

	err = sameDatabase(ctx, child)
	require.Error(t, err, "两库不同时 sameDatabase 必须报错，否则自证形同虚设")
	require.Contains(t, err.Error(), parent.database, "错误里必须出现父进程的库名")
	require.Contains(t, err.Error(), child.database, "错误里必须出现子进程的库名")
	t.Logf("自证按预期失败：%v", err)

	// 库集合自证：本用例只新增了自己创建的那一个库。
	databasesAfter, err := crossZoneDatabaseNames(ctx)
	require.NoError(t, err)
	want := append(append([]string{}, databasesBefore...), foreignName)
	require.ElementsMatch(t, want, databasesAfter,
		"反向控制只应新增本用例自己创建的那一个库，实际前后：%v → %v", databasesBefore, databasesAfter)
	t.Logf("库集合只多了本用例创建的库（%d → %d）：%v", len(databasesBefore), len(databasesAfter), databasesAfter)
}

// crossZoneSyntheticForeignIdentityControl 在**调用方的显式专库**上做对照。
//
// 这里刻意不连第二个库：显式 DSN 的契约只有一个专库，要求维护库或第二库的 CONNECT
// 就等于给调用方加了一道没写进契约的授权前提（评论 895 的第一条阻断）。所以用真实连接
// 读父库标识，只把 database 分量换成一个不可能存在的名字，再让 sameDatabase 比较 ——
// 断言的是比较逻辑本身会拒绝异库，日志里明写它不是真实跨库。
func crossZoneSyntheticForeignIdentityControl(t *testing.T, ctx context.Context, parent crossZoneDBID) {
	t.Helper()

	// parent 就是 crossZoneDBIdentity 从真实连接读出来的标识，不是照抄常量。
	require.NotEmpty(t, parent.database)
	require.NotEmpty(t, parent.port)

	foreign := parent
	foreign.database = "cross-zone-foreign-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	require.NotEqual(t, parent.database, foreign.database)

	err := sameDatabase(ctx, foreign)
	require.Error(t, err, "合成的异库 identity 必须被 sameDatabase 拒绝")
	require.Contains(t, err.Error(), parent.database, "错误里必须出现父进程的库名")
	require.Contains(t, err.Error(), foreign.database, "错误里必须出现合成的异库名")
	t.Logf("反向控制=合成 identity（调用方未提供第二库）：parent=%s synthetic=%s；sameDatabase 拒绝：%v",
		parent, foreign, err)
}

// crossZoneStateTimezone 用一条独立连接读另一个库里的 state 表，作为发布落点的证据。
func crossZoneStateTimezone(t *testing.T, ctx context.Context, dsn, table string) string {
	t.Helper()
	db, err := openSQLWithRetry(ctx, dsn, 10*time.Second)
	require.NoError(t, err, "连到目标库读 state：%s", scrubDSN(dsn))
	defer func() { _ = db.Close() }()
	var zone string
	require.NoError(t, db.QueryRowContext(ctx,
		`SELECT timezone_name FROM `+table+` WHERE id = 1`).Scan(&zone))
	return zone
}

// crossZoneCreateForeignDatabase 在自有实例上建一个唯一名的库，返回库名。
//
// 三条约束来自评论 895：建前断言同名库不存在；cleanup 只 DROP 这一个名字（绝不
// `DROP DATABASE IF EXISTS`）；库名带 pid 与随机后缀，避免与任何人预置的库撞名。
func crossZoneCreateForeignDatabase(t *testing.T, ctx context.Context) string {
	t.Helper()

	name := fmt.Sprintf("sub2api_cross_zone_%d_%s",
		os.Getpid(), strings.ReplaceAll(uuid.NewString(), "-", "")[:8])
	require.LessOrEqual(t, len(name), 63, "PostgreSQL 标识符上限 63 字节：%s", name)

	var exists bool
	require.NoError(t, integrationDB.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)`, name).Scan(&exists))
	require.False(t, exists, "唯一库名不应已存在：%s", name)

	// TEMPLATE template0：不依赖 template1 的连接状态，也不会继承任何库的对象。
	if _, err := integrationDB.ExecContext(ctx,
		`CREATE DATABASE `+pq.QuoteIdentifier(name)+` TEMPLATE template0`); err != nil {
		t.Fatalf("在自有实例上建反向控制用的第二个库 %s: %v", name, err)
	}
	t.Logf("反向控制建库：%s（建前 pg_database 回读不存在=false，cleanup 只删这个名字）", name)

	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		// FORCE 只作用于这一个名字：子进程已经退出，正常不会有人连着它，
		// 但万一连接回收慢一拍，也不该让 cleanup 卡在「being accessed by other users」。
		if _, err := integrationDB.ExecContext(cleanCtx,
			`DROP DATABASE `+pq.QuoteIdentifier(name)+` WITH (FORCE)`); err != nil {
			t.Errorf("清理本用例自己创建的库 %s: %v", name, err)
			return
		}
		// 回读证明 cleanup 真的只删了这一个名字，而不是「执行过 DROP 语句」就算完。
		remaining, err := crossZoneDatabaseNames(cleanCtx)
		if err != nil {
			t.Errorf("清理后回读库集合: %v", err)
			return
		}
		for _, db := range remaining {
			if db == name {
				t.Errorf("cleanup 后库 %s 仍然存在：%v", name, remaining)
				return
			}
		}
		t.Logf("cleanup 已删除本用例创建的库 %s，回读库集合：%v", name, remaining)
	})
	return name
}

// TestUsageCrossZoneIdentityProbeOnParentDatabase 是 identity-only 探针的正控。
//
// 它证明探针指向**同一个库**时：连得上、读到的标识与父进程逐项相等、且看到迁移建过的
// 汇总表（true）。没有这条，「探针永远连不上」或「探针永远报 false」都会让依赖它的
// 自证看起来是绿的。它同时是 `sameDatabase` 的负向对照：同一个库必须返回 nil。
func TestUsageCrossZoneIdentityProbeOnParentDatabase(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	parent, err := crossZoneDBIdentity(ctx, integrationDB)
	require.NoError(t, err)

	child, out, err := crossZoneIdentityProbeRun(ctx, integrationDSN)
	require.NoError(t, err, "identity-only 探针连父进程库必须成功：\n%s", out)
	require.Equal(t, parent, child.id, "探针指向父进程库时库标识必须相等")
	require.True(t, child.hasRollupTable,
		"父进程库里有迁移建过的 usage_key_daily_state，探针必须报 true")
	require.NoError(t, sameDatabase(ctx, child.id),
		"同一个库时 sameDatabase 必须返回 nil")
	t.Logf("探针正控：库=%s 含汇总表=%t", child.id, child.hasRollupTable)
}

// crossZoneFixture 造一份「一个跨时区边界行 + 三天常规样本」的夹具，并以读节点
// （UTC）的口径回填发布，使 state.timezone_name = UTC。
func crossZoneFixture(t *testing.T) (fx *usageHTTPFixture, edge time.Time, edgeUTC, edgeOther string) {
	t.Helper()
	fx = newUsageHTTPFixture(t)
	today, _, _ := fx.seedRows(t)
	// 20:00 UTC 的行在 UTC 日历是 D 日，在 Asia/Shanghai 日历是 D+1 日 —— 两个
	// 日历的日键必然不同，这个用例才有区分力。
	edge = today.AddDate(0, 0, -4).Add(20 * time.Hour)
	seedUsageLog(t, fx.f.apiKeyID, fx.f.userID, fx.f.groupID, fx.f.accountID, edge,
		"edge", "edge", i64(60), i64(10), i64(0), i64(0), 1.25, 1, i64(100))
	fx.backfill(t, today, edge)

	shanghai, err := time.LoadLocation("Asia/Shanghai")
	require.NoError(t, err)
	return fx, edge, edge.UTC().Format("2006-01-02"), edge.In(shanghai).Format("2006-01-02")
}

// crossZoneHTTPTimeout 给本文件所有 HTTP 请求一个上界。
//
// 没有上界的客户端在闸门没被放开时会永久挂起，而 `httptest.Server.Close` 又要等
// 未完成的处理器返回 —— 两者叠加就是评论 835 里「Close 卡住、整个测试超时」的形态。
const crossZoneHTTPTimeout = 30 * time.Second

func crossZoneHTTPClient() *http.Client {
	return &http.Client{Timeout: crossZoneHTTPTimeout}
}

// usageDays 是 daily_usage 的 date → requests。
type usageDays map[string]float64

// usageResult 是一次 /v1/usage 的原始结果，断言留给测试主 goroutine。
type usageResult struct {
	days  usageDays
	usage map[string]any
	body  []byte
	err   error
}

// fetchUsageRaw 发一次 /v1/usage 并解析，**不做任何断言**。
//
// 断言必须在测试主 goroutine 上做：testify 的 require 在非测试 goroutine 里触发
// runtime.Goexit 之后不会再把结果发回 channel，主 goroutine 就永久阻塞在 <-ch。
// 那正是「闸门没放开 + 测试超时」的另一半成因，所以解析与断言必须分开。
func fetchUsageRaw(ctx context.Context, url string) usageResult {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return usageResult{err: err}
	}
	resp, err := crossZoneHTTPClient().Do(req)
	if err != nil {
		return usageResult{err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return usageResult{err: err}
	}
	if resp.StatusCode != http.StatusOK {
		return usageResult{body: body, err: fmt.Errorf("HTTP %d: %s", resp.StatusCode, clipBody(body))}
	}
	var out map[string]any
	if err := json.Unmarshal(body, &out); err != nil {
		return usageResult{body: body, err: fmt.Errorf("解析响应: %w（原始 %d 字节）", err, len(body))}
	}
	raw, ok := out["daily_usage"].([]any)
	if !ok {
		return usageResult{body: body, err: fmt.Errorf("响应必须含 daily_usage 数组")}
	}
	days := usageDays{}
	for _, item := range raw {
		row, ok := item.(map[string]any)
		if !ok {
			continue
		}
		date, _ := row["date"].(string)
		requests, _ := row["requests"].(float64)
		days[date] = requests
	}
	return usageResult{days: days, usage: out, body: body}
}

func clipBody(body []byte) string {
	const max = 400
	if len(body) <= max {
		return string(body)
	}
	return string(body[:max]) + "…"
}

// fetchUsage 同步发一次请求，断言在调用方（测试主 goroutine）。
func fetchUsage(t *testing.T, url string) usageResult {
	t.Helper()
	res := fetchUsageRaw(context.Background(), url)
	require.NoError(t, res.err, "GET %s（原始 %d 字节）", url, len(res.body))
	return res
}

// fetchUsageDays 解析 /v1/usage 的 daily_usage 成 date → requests。
func fetchUsageDays(t *testing.T, url string) (usageDays, map[string]any) {
	t.Helper()
	res := fetchUsage(t, url)
	return res.days, res.usage
}

// fetchUsageAsync 在后台发一次请求，结果经 channel 回主 goroutine。
func fetchUsageAsync(ctx context.Context, url string) <-chan usageResult {
	ch := make(chan usageResult, 1)
	go func() { ch <- fetchUsageRaw(ctx, url) }()
	return ch
}

// awaitUsage 收后台请求的结果；ctx 到期说明闸门没被放开或请求挂住，直接失败。
//
// 用 select 而不是裸 <-ch：后台 goroutine 无论因为什么原因没有结果，这里都会在
// ctx 到期时有界地失败，而不是把整个测试拖到 go test 的全局超时。
func awaitUsage(t *testing.T, ctx context.Context, ch <-chan usageResult, what string) usageResult {
	t.Helper()
	select {
	case res := <-ch:
		require.NoError(t, res.err, "%s（原始 %d 字节）", what, len(res.body))
		return res
	case <-ctx.Done():
		t.Fatalf("%s 未在期限内返回：%v", what, ctx.Err())
		return usageResult{}
	}
}

// rawDayCounts 按数据库会话日历（= 慢路径 date_trunc 口径）从 usage_logs 现算日键。
//
// 不拿 Go 算日期：测试进程的时区在子进程里会被改成 Asia/Shanghai，只有数据库侧
// 现算才能代表「慢路径与 raw 段」的真实口径。
func rawDayCounts(t *testing.T, apiKeyID int64, start, end time.Time) usageDays {
	t.Helper()
	rows, err := integrationDB.QueryContext(context.Background(), `
		SELECT to_char(date_trunc('day', created_at), 'YYYY-MM-DD'), COUNT(*)
		FROM usage_logs
		WHERE api_key_id = $1 AND created_at >= $2 AND created_at < $3
		GROUP BY 1`, apiKeyID, start, end)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	out := usageDays{}
	for rows.Next() {
		var day string
		var n int64
		require.NoError(t, rows.Scan(&day, &n))
		out[day] = float64(n)
	}
	require.NoError(t, rows.Err())
	return out
}

// gatedUsage 是带自释放闸门的测试服务。
//
// 闸门必须在**任何**退出路径被放开一次：断言失败走 t.Fatalf 时测试体后面的
// `open()` 不会执行，而挂住的处理器会让 srv.Close 无限等待。所以把「放开闸门」
// 注册成 cleanup（在 srv.Close 之后注册 → 逆序先跑），并用 sync.Once 保证测试体里
// 显式放开与 cleanup 放开不会 double-close。
type gatedUsage struct {
	*reviewQueryGate
	srv  *httptest.Server
	once sync.Once
}

// open 放开闸门；重复调用是安全的。
func (g *gatedUsage) open() { g.once.Do(func() { close(g.release) }) }

func (g *gatedUsage) URL() string { return g.srv.URL }

// gatedUsageServer 用注入闸门的仓储起一个只挂 /v1/usage 的服务。
//
// 闸门 match 指定要暂停的 SQL 常量；命中时关闭 ready 并等 release，期间不改变
// 任何 SQL 语义。
func gatedUsageServer(t *testing.T, fx *usageHTTPFixture, match string) (*httptest.Server, *gatedUsage) {
	t.Helper()
	g := &reviewQueryGate{integrationDB, match, make(chan struct{}), make(chan struct{})}
	svc := service.ProvideUsageService(
		NewUsageLogRepository(integrationEntClient, integrationDB), nil, integrationEntClient, nil, nil,
		newUsageKeyDailyRollupRepositoryWithSQL(g),
		newUsageKeyModelDailyRollupRepositoryWithSQL(g),
	)
	h := handler.NewGatewayHandler(nil, nil, nil, nil, nil, nil, nil, svc, nil, nil, nil, nil, nil, nil, nil)
	r := gin.New()
	r.GET("/v1/usage", func(c *gin.Context) {
		c.Set(string(mw.ContextKeyUser), mw.AuthSubject{UserID: fx.f.userID})
		c.Set(string(mw.ContextKeyAPIKey), &service.APIKey{
			ID: fx.f.apiKeyID, UserID: fx.f.userID, Quota: 1, Status: service.StatusAPIKeyActive,
		})
		h.Usage(c)
	})
	srv := httptest.NewServer(r)
	gu := &gatedUsage{reviewQueryGate: g, srv: srv}
	// 注册顺序即执行逆序：先 open，后 Close。
	t.Cleanup(srv.Close)
	t.Cleanup(gu.open)
	return srv, gu
}

// waitGate 等闸门命中；超时说明被测 SQL 根本没走这条分支，用例不该静默通过。
func waitGate(t *testing.T, ctx context.Context, g *reviewQueryGate) {
	t.Helper()
	select {
	case <-g.ready:
	case <-ctx.Done():
		t.Fatalf("闸门未命中：%q", g.query)
	}
}

// TestUsageRollupCrossZonePublishDaily 锁定 keyDailyPointsSQL 的三时区判据。
func TestUsageRollupCrossZonePublishDaily(t *testing.T) {
	fx, edge, edgeUTC, edgeOther := crossZoneFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	t.Logf("读节点库：%s", mustDBIdentity(t, ctx))

	// 关汇总的原查询基线：慢路径按数据库会话日历（UTC）归日。
	fx.toggle(false)
	raw, _ := fetchUsageDays(t, fx.server.URL+"/v1/usage?days=7&timezone=Asia%2FShanghai")
	fx.toggle(true)
	require.Equal(t, float64(1), raw[edgeUTC], "原查询必须把边界行归到 UTC 日历那一天")
	require.NotContains(t, raw, edgeOther, "原查询不得出现 Shanghai 日历的次日")

	// 独立现算一遍：证明 raw 侧确实来自 usage_logs 而不是某个被缓存的快照。
	now := time.Now()
	direct := rawDayCounts(t, fx.f.apiKeyID, now.AddDate(0, 0, -7), now.AddDate(0, 0, 1))
	require.Equal(t, float64(1), direct[edgeUTC], "usage_logs 现算必须与慢路径同口径")
	require.NotContains(t, direct, edgeOther)

	// 发布前的新请求：state 仍是 UTC，快路径能读桶（与 raw 相同）。
	before, _ := fetchUsageDays(t, fx.server.URL+"/v1/usage?days=7&timezone=Asia%2FShanghai")
	require.Equal(t, raw, before)

	srv, g := gatedUsageServer(t, fx, keyDailyPointsSQL)
	done := fetchUsageAsync(ctx, srv.URL+"/v1/usage?days=7&timezone=Asia%2FShanghai")
	waitGate(t, ctx, g.reviewQueryGate)

	// 在途请求停在日点 SQL 前，另一个节点以 Asia/Shanghai 回填并发布。
	runCrossZoneWriter(t, ctx)

	// 发布后的新请求：同样必须回落 raw（state 时区已不是读节点的 UTC）。
	fresh, _ := fetchUsageDays(t, fx.server.URL+"/v1/usage?days=7&timezone=Asia%2FShanghai")
	require.Equal(t, raw, fresh, "发布后的新请求必须与原查询一致")

	g.open()
	res := awaitUsage(t, ctx, done, "在途请求")
	t.Logf("edge_utc=%s utc_day=%s shanghai_day=%s raw=%v before=%v fresh=%v in_flight=%v",
		edge.UTC(), edgeUTC, edgeOther, raw, before, fresh, res.days)
	require.Equal(t, raw, res.days,
		"跨时区发布后的在途请求必须回落 raw：桶的日键与读节点日历不同，不能读")
	require.NotContains(t, res.days, edgeOther,
		"在途请求不得把 UTC 日历的用量记到 Shanghai 日历的次日")
}

// TestUsageRollupCrossZonePublishModel 锁定 keyModelPointsSQL 的同构判据。
//
// 窗口取「边界行所在 UTC 日历日的整天」：这一天在 UTC 日历下有一行（11-29 20:00），
// 而在 Shanghai 日历下这一行属于 11-30。发布成 Shanghai 桶之后，若快照仍认为桶可用，
// rollup 段会按 UTC 日键 [11-29, 11-30) 去取一个根本不存在于该键上的桶 —— 这一天
// 两边都不覆盖，model_stats 直接丢掉这个模型。回落 raw 才得到 1 次。
func TestUsageRollupCrossZonePublishModel(t *testing.T) {
	fx, edge, edgeUTC, _ := crossZoneFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	// 窗口 = edge 所在 UTC 日的整天，经 HTTP 的 start_date / end_date 表达。
	window := "start_date=" + edgeUTC + "&end_date=" + edgeUTC
	usageURL := func(base string) string {
		return base + "/v1/usage?days=1&" + window + "&timezone=Asia%2FShanghai"
	}

	fx.toggle(false)
	raw := fetchUsage(t, usageURL(fx.server.URL))
	fx.toggle(true)
	require.Contains(t, mustJSON(t, raw.usage["model_stats"]), "edge",
		"原查询必须在这个 UTC 日窗口里看到 boundary 模型，否则用例没有前提")

	srv, g := gatedUsageServer(t, fx, keyModelPointsSQL)
	done := fetchUsageAsync(ctx, usageURL(srv.URL))
	waitGate(t, ctx, g.reviewQueryGate)
	runCrossZoneWriter(t, ctx)
	g.open()
	got := awaitUsage(t, ctx, done, "在途请求")

	t.Logf("raw model_stats=%s", mustJSON(t, raw.usage["model_stats"]))
	t.Logf("in_flight model_stats=%s", mustJSON(t, got.usage["model_stats"]))
	require.JSONEq(t, mustJSON(t, raw.usage["model_stats"]), mustJSON(t, got.usage["model_stats"]),
		"跨时区发布后的在途请求，model_stats 必须与原查询逐字段相同")
	require.Equal(t, edge.UTC().Format("2006-01-02"), edgeUTC)
}

// TestUsageRollupCrossZonePublishTotals 锁定 keyDailyTotalsSQL 的同构判据。
//
// 窗口取「边界行所在 UTC 日历日的整天」[11-29, 11-30)。发布成 Shanghai 桶之后，
// 该行落在 day=11-30 的桶里，而 11-30 已经不在 [lo, hi) 内；raw 段又从 hi=11-30
// 开始 —— 这一天两边都不覆盖，合计从 1 掉到 0。回落 raw 才得到 1。
func TestUsageRollupCrossZonePublishTotals(t *testing.T) {
	fx, edge, _, _ := crossZoneFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	// 窗口 = 边界行所在 UTC 日历日的整天。测试进程与 DB 会话都是 UTC
	// （TestMain 的 timezone.Init("UTC") + DSN 的 TimeZone=UTC），所以这里算出的
	// 日界与慢路径 `date_trunc('day', created_at)` 同源。
	start := service.GroupUsageTodayStart(edge)
	end := service.GroupUsageTodayStart(edge.Add(24 * time.Hour))

	// 原查询口径的合计直接由 usage_logs 现算（按数据库会话日历聚合，与慢路径同源）。
	var want service.UsageKeyDailyPoint
	require.NoError(t, integrationDB.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
		       COALESCE(SUM(cache_creation_tokens),0), COALESCE(SUM(cache_read_tokens),0),
		       COALESCE(SUM(total_cost),0), COALESCE(SUM(actual_cost),0)
		FROM usage_logs
		WHERE api_key_id = $1 AND created_at >= $2 AND created_at < $3`,
		fx.f.apiKeyID, start, end).Scan(
		&want.Requests, &want.InputTokens, &want.OutputTokens,
		&want.CacheCreationTokens, &want.CacheReadTokens, &want.TotalCost, &want.ActualCost))
	require.EqualValues(t, 1, want.Requests, "这个 UTC 日窗口必须正好覆盖边界行，否则用例没有前提")

	g := &reviewQueryGate{integrationDB, keyDailyTotalsSQL, make(chan struct{}), make(chan struct{})}
	openOnce := sync.Once{}
	t.Cleanup(func() { openOnce.Do(func() { close(g.release) }) })
	repo := newUsageKeyDailyRollupRepositoryWithSQL(g)
	type totalsResult struct {
		got map[int64]service.UsageKeyDailyPoint
		err error
	}
	done := make(chan totalsResult, 1)
	go func() {
		got, err := repo.TotalsForKeys(ctx, []int64{fx.f.apiKeyID}, start, end, time.Now(), "Asia/Shanghai")
		done <- totalsResult{got: got, err: err}
	}()
	waitGate(t, ctx, g)

	runCrossZoneWriter(t, ctx)
	openOnce.Do(func() { close(g.release) })

	select {
	case res := <-done:
		require.NoError(t, res.err)
		row := res.got[fx.f.apiKeyID]
		t.Logf("totals fast=%+v raw=%+v", row, want)
		require.Equal(t, want.Requests, row.Requests, "在途合计必须与原查询一致")
		require.InDelta(t, want.TotalCost, row.TotalCost, 1e-9, "在途费用必须与原查询一致")
		require.InDelta(t, want.ActualCost, row.ActualCost, 1e-9)
		require.Equal(t, want.InputTokens, row.InputTokens)
		require.Equal(t, want.OutputTokens, row.OutputTokens)
	case <-ctx.Done():
		t.Fatalf("在途合计未在期限内返回：%v", ctx.Err())
	}
}

// TestUsageRollupThreeWayTimezoneEqualityReadsBuckets 是正控。
//
// state 时区 = 读节点分日时区 = 请求时区（三者都是 UTC）时，桶必须仍然参与。
// 用「把昨天的日桶标成 71 次」来证明来源：读到 71 说明走的是桶，读到 1 说明
// 快路径被静默关闭 —— 后者会让所有「快慢相等」的断言都变成假绿。
func TestUsageRollupThreeWayTimezoneEqualityReadsBuckets(t *testing.T) {
	fx, a := matrixFixture(t)
	require.Equal(t, "UTC", a.tz, "本用例以 UTC 作为读节点与桶时区")
	yesterdayDay := localDayString(t, a.yesterday)

	res, err := integrationDB.ExecContext(context.Background(),
		`UPDATE usage_key_daily SET requests = 71 WHERE api_key_id = $1 AND day = $2::date`,
		fx.f.apiKeyID, yesterdayDay)
	require.NoError(t, err)
	affected, err := res.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, affected, "必须命中一个日桶，否则测不到来源")

	var stateZone string
	require.NoError(t, integrationDB.QueryRowContext(context.Background(),
		`SELECT timezone_name FROM usage_key_daily_state WHERE id = 1`).Scan(&stateZone))
	require.Equal(t, a.tz, stateZone, "state 时区必须与读节点一致")

	fx.toggle(true)
	days, _ := fetchUsageDays(t, fx.server.URL+"/v1/usage?days=7")
	require.Equal(t, float64(71), days[yesterdayDay],
		"三者时区相同时必须读到桶（71），读不到说明快路径被静默关闭")
}

// TestCrossZoneDBIdentityComparison 直接测库标识比较的三个分量。
//
// 这是「自证断言真的会失败」的纯函数级覆盖：TestUsageCrossZoneWriterRejectsForeignDatabase
// 只覆盖「换库名」一种形态，而多人同时跑集成测试时最容易撞的是「两个实例上各有一个
// sub2api_test」—— 只比 database 会放过它。
func TestCrossZoneDBIdentityComparison(t *testing.T) {
	base := crossZoneDBID{database: "sub2api_test", addr: "172.17.0.20/32", port: "5432"}

	require.NoError(t, compareCrossZoneDBIdentity(base, base), "三项全等必须通过")

	cases := []struct {
		name  string
		child crossZoneDBID
		want  string
	}{
		{"换库名", crossZoneDBID{database: "other", addr: base.addr, port: base.port}, "other"},
		{"同名库不同实例", crossZoneDBID{database: base.database, addr: "172.17.0.99/32", port: base.port}, "172.17.0.99"},
		{"同名库同实例不同端口", crossZoneDBID{database: base.database, addr: base.addr, port: "5433"}, "5433"},
	}
	for _, c := range cases {
		err := compareCrossZoneDBIdentity(base, c.child)
		require.Error(t, err, "%s：必须报错", c.name)
		require.Contains(t, err.Error(), base.database, "%s：错误里要有父库名", c.name)
		require.Contains(t, err.Error(), c.want, "%s：错误里要能看出差异在哪", c.name)
	}
}

// mustDBIdentity 读取父进程的库标识，供日志留证。
func mustDBIdentity(t *testing.T, ctx context.Context) string {
	t.Helper()
	id, err := crossZoneDBIdentity(ctx, integrationDB)
	require.NoError(t, err)
	return id.String()
}

// stateTimezone 读取某张汇总状态表的 timezone_name（只用于测试夹具自检）。
func stateTimezone(t *testing.T, table string) string {
	t.Helper()
	var zone string
	require.NoError(t, integrationDB.QueryRowContext(context.Background(),
		`SELECT timezone_name FROM `+table+` WHERE id = 1`).Scan(&zone))
	return zone
}

// crossZoneDatabaseNames 列实例上当前可连接的普通库，用于「本用例不删任何库」的自证。
//
// `newIsolatedIntegrationDB`（customer_media_tariff_integration_test.go:25）会为每条
// 用例临时建一个 `integration_<uuid>` 库并在 cleanup 里删掉，那些库与本用例无关，
// 也是并发跑完整套件时库集合抖动唯一的来源。自证因此只看「不以 integration_ 开头」
// 的那些库：预置的同名库、父进程库、借用目标都在这一侧。
func crossZoneDatabaseNames(ctx context.Context) ([]string, error) {
	rows, err := integrationDB.QueryContext(ctx, `
		SELECT datname FROM pg_database
		WHERE datallowconn AND NOT datistemplate AND datname NOT LIKE 'integration\_%'
		ORDER BY datname`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// crossZoneIdentityProbeResult 是 identity-only 子进程回报的两项事实。
type crossZoneIdentityProbeResult struct {
	id             crossZoneDBID
	hasRollupTable bool
}

// crossZoneIdentityProbeRun 起一个只回报库标识与 catalog 事实的子进程
// （不跑迁移、不写库、不连 Redis）。
//
// 这是反向控制的「真实子进程」那一半：它确实换了进程、确实另开了一条到另一个库的连接，
// 只是刻意不做任何写入 —— 所以它既不需要 CREATEDB，也不会污染借来的库。
func crossZoneIdentityProbeRun(ctx context.Context, dsn string) (crossZoneIdentityProbeResult, string, error) {
	var res crossZoneIdentityProbeResult
	bin, err := os.Executable()
	if err != nil {
		return res, "", err
	}
	probe := exec.CommandContext(ctx, bin, "-test.run=^$")
	probe.Env = append(os.Environ(),
		"SUB2API_TEST_IDENTITY_ONLY=1",
		"SUB2API_TEST_POSTGRES_DSN_CHILD="+dsn,
	)
	out, runErr := probe.CombinedOutput()
	text := string(out)
	if runErr != nil {
		return res, text, fmt.Errorf("identity-only 子进程失败: %w", runErr)
	}
	var sawIdentity, sawTables bool
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, crossZoneChildIdentityMarker):
			id, err := parseCrossZoneDBID(strings.TrimPrefix(line, crossZoneChildIdentityMarker))
			if err != nil {
				return res, text, err
			}
			res.id, sawIdentity = id, true
		case strings.HasPrefix(line, crossZoneChildRollupTablesMarker):
			raw := strings.TrimPrefix(line, crossZoneChildRollupTablesMarker)
			switch raw {
			case "true":
				res.hasRollupTable = true
			case "false":
				res.hasRollupTable = false
			default:
				return res, text, fmt.Errorf("子进程的 catalog 回报无法解析：%q", raw)
			}
			sawTables = true
		}
	}
	if !sawIdentity || !sawTables {
		return res, text, fmt.Errorf("子进程没有报告完整事实（identity=%t tables=%t，前缀 %s / %s）",
			sawIdentity, sawTables, crossZoneChildIdentityMarker, crossZoneChildRollupTablesMarker)
	}
	return res, text, nil
}

// crossZoneDSNWithDatabase 把 DSN 指到同实例上的另一个库，供自证的反向控制使用。
//
// 支持 URL 与 key=value 两种 DSN 形式：CI 与本机 Testcontainers 都是 URL 形式，
// key=value 形式按 lib/pq 的规则追加 dbname。
func crossZoneDSNWithDatabase(dsn, database string) (string, error) {
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		u, err := url.Parse(dsn)
		if err != nil {
			return "", err
		}
		u.Path = "/" + database
		return u.String(), nil
	}
	if strings.TrimSpace(dsn) == "" {
		return "", fmt.Errorf("DSN 为空，无法构造反向控制连接串")
	}
	return dsn + " dbname=" + database, nil
}
