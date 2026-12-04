// 连库集成测试：在真实 MySQL 上验证 preflight 门禁依赖的探测 SQL 与判定是否被正确串起来。
//
// 无 DB_MIGRATION_TEST_DSN 时全部跳过，保证没有 MySQL 的机器也能跑 build_test.sh。
// 设置 DSN 后才会连库；测试自建临时表并在结束时清理，不碰已有业务表。
// DSN 指向的账号需要有建表权限；PROCESS 权限不是必需的——无权限时预检应降级为人工确认，
// 这本身也是本测试要覆盖的一个分支。
package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// openTestDB 连库；未配置 DSN 时跳过整个测试。
func openTestDB(t *testing.T) (*sql.DB, context.Context) {
	t.Helper()
	dsn := os.Getenv("DB_MIGRATION_TEST_DSN")
	if strings.TrimSpace(dsn) == "" {
		t.Skip("未设置 DB_MIGRATION_TEST_DSN，跳过连库集成测试")
	}
	db, err := OpenDB(DBConfig{DSN: dsn, MaxOpenConns: 3, MaxIdleConns: 1})
	if err != nil {
		t.Fatalf("连接测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	return db, ctx
}

// setupItTable 建一张测试用的源表，返回表名；测试结束自动删除。
func setupItTable(t *testing.T, db *sql.DB, ctx context.Context, suffix string) string {
	t.Helper()
	table := fmt.Sprintf("it_pf_%s_%d", suffix, time.Now().UnixNano()%1000000000)
	drop := func(name string) { _, _ = db.ExecContext(ctx, "DROP TABLE IF EXISTS `"+name+"`") }
	drop(table)
	t.Cleanup(func() { drop(table) })
	_, err := db.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE %s (
		id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
		amount DECIMAL(20,2) NOT NULL,
		created_at DATETIME NOT NULL
	) ENGINE=InnoDB`, "`"+table+"`"))
	if err != nil {
		t.Fatalf("建测试表失败: %v", err)
	}
	return table
}

func itTableCfg(table string) *TableCfg {
	return &TableCfg{
		Name:         table,
		Mode:         ModeConditional,
		ArchiveTable: table + "_archive",
		Condition:    "id > 0",
		BatchSize:    100,
	}
}

// TestIntegrationPreflightGateSQL 验证门禁 SQL 在真实库上的端到端结果。
func TestIntegrationPreflightGateSQL(t *testing.T) {
	db, ctx := openTestDB(t)

	// 场景一：干净表 + 归档表存在，预检不应出现硬否决。
	t.Run("clean_table", func(t *testing.T) {
		tbl := setupItTable(t, db, ctx, "clean")
		arch := tbl + "_archive"
		if _, err := db.ExecContext(ctx, fmt.Sprintf(
			"CREATE TABLE `%s` LIKE `%s`", arch, tbl)); err != nil {
			t.Fatalf("建归档表失败: %v", err)
		}
		t.Cleanup(func() { _, _ = db.ExecContext(ctx, "DROP TABLE IF EXISTS `"+arch+"`") })
		cfg := &Config{Checkpoint: CheckpointCfg{Dir: t.TempDir()}}
		result, required, err := RunPreflight(ctx, db, cfg, itTableCfg(tbl))
		if err != nil {
			t.Fatalf("预检执行失败: %v", err)
		}
		if result.HasFail() {
			t.Fatalf("干净表不应有硬否决: %+v", result.Items)
		}
		if len(required) == 0 {
			t.Fatal("人工确认项不应为空（至少有冻结写入、条件列、备份等）")
		}
		// 归档表已存在但无进度文件且有数据，应转人工确认来源。
		if _, err := db.ExecContext(ctx, fmt.Sprintf("INSERT INTO `%s` (amount, created_at) VALUES (1.00, NOW())", arch)); err != nil {
			t.Fatal(err)
		}
		result2, _, err := RunPreflight(ctx, db, cfg, itTableCfg(tbl))
		if err != nil {
			t.Fatal(err)
		}
		var archiveSourceManual bool
		for _, item := range result2.Items {
			if item.ID == PreflightIDArchiveState && item.Status == PreflightManual {
				archiveSourceManual = true
			}
		}
		if !archiveSourceManual {
			t.Fatalf("归档表有数据但无进度文件应转人工确认: %+v", result2.Items)
		}
	})

	// 场景二：级联外键、DELETE 触发器、不含主键列的唯一索引 → 硬否决/人工确认。
	t.Run("dangerous_schema", func(t *testing.T) {
		tbl := setupItTable(t, db, ctx, "danger")
		child := tbl + "_child"
		if _, err := db.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE %s (
			id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
			parent_id BIGINT NOT NULL,
			KEY idx_parent (parent_id),
			CONSTRAINT fk_it_parent FOREIGN KEY (parent_id) REFERENCES %s(id) ON DELETE CASCADE
		) ENGINE=InnoDB`, "`"+child+"`", "`"+tbl+"`")); err != nil {
			t.Fatalf("建子表失败: %v", err)
		}
		t.Cleanup(func() { _, _ = db.ExecContext(ctx, "DROP TABLE IF EXISTS `"+child+"`") })
		if _, err := db.ExecContext(ctx, fmt.Sprintf(
			"CREATE TRIGGER `%s_trg` AFTER DELETE ON `%s` FOR EACH ROW SET @it_dummy = 1", tbl, tbl)); err != nil {
			t.Fatalf("建触发器失败: %v", err)
		}
		t.Cleanup(func() { _, _ = db.ExecContext(ctx, "DROP TRIGGER IF EXISTS `"+tbl+"_trg`") })
		if _, err := db.ExecContext(ctx, fmt.Sprintf(
			"CREATE UNIQUE INDEX `uk_amount` ON `%s` (amount)", tbl)); err != nil {
			t.Fatalf("建唯一索引失败: %v", err)
		}
		cfg := &Config{Checkpoint: CheckpointCfg{Dir: t.TempDir()}}
		result, _, err := RunPreflight(ctx, db, cfg, itTableCfg(tbl))
		if err != nil {
			t.Fatalf("预检执行失败: %v", err)
		}
		if !result.HasFail() {
			t.Fatalf("级联外键应触发硬否决: %+v", result.Items)
		}
		status := itemStatus(result, PreflightIDInboundFK)
		if status != PreflightFail {
			t.Fatalf("入向外键应为硬否决，实际 %s", status)
		}
		if s := itemStatus(result, PreflightIDDeleteTrig); s != PreflightManual {
			t.Fatalf("DELETE 触发器应转人工确认，实际 %s", s)
		}
		if s := itemStatus(result, PreflightIDUniqueIdx); s != PreflightManual {
			t.Fatalf("不含主键列的唯一索引应转人工确认，实际 %s", s)
		}
	})

	// 场景三：长事务与权限探测必须真正执行，且无 PROCESS 时降级人工确认而不是假通过。
	t.Run("long_trx_and_grants", func(t *testing.T) {
		tbl := setupItTable(t, db, ctx, "trx")
		if _, err := db.ExecContext(ctx, fmt.Sprintf("CREATE TABLE `%s_archive` LIKE `%s`", tbl, tbl)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = db.ExecContext(ctx, "DROP TABLE IF EXISTS `"+tbl+"_archive`") })
		cfg := &Config{Checkpoint: CheckpointCfg{Dir: t.TempDir()}}
		result, required, err := RunPreflight(ctx, db, cfg, itTableCfg(tbl))
		if err != nil {
			t.Fatal(err)
		}
		status := itemStatus(result, PreflightIDLongTrx)
		grants, grantsErr := probeGrants(ctx, db)
		if grantsErr != nil {
			// 权限读不到：必须降级人工确认。
			if status != PreflightManual {
				t.Fatalf("权限读不到时长事务应转人工确认，实际 %s", status)
			}
		} else if !HasProcessPrivilege(grants) {
			// 无 PROCESS：INNODB_TRX 只看得到本账号事务，必须降级人工确认。
			if status != PreflightManual {
				t.Fatalf("无 PROCESS 权限时长事务应转人工确认，实际 %s", status)
			}
		} else if status != PreflightPass && status != PreflightManual {
			t.Fatalf("有权限时长事务结论异常: %s", status)
		}
		// 账号权限项永远转人工确认（最小权限由人核对）。
		if itemStatus(result, PreflightIDGrants) != PreflightManual {
			t.Fatal("账号权限应恒为人工确认项")
		}
		found := false
		for _, item := range required {
			if item.ID == ManualGrants.ID {
				found = true
			}
		}
		if !found {
			t.Fatal("人工确认清单应包含账号权限项")
		}
	})
}

// itemStatus 取某个核对项的状态；缺失返回空串。
func itemStatus(r *PreflightResult, id string) PreflightStatus {
	for _, item := range r.Items {
		if item.ID == id {
			return item.Status
		}
	}
	return ""
}

// TestIntegrationGateExact 验证第二档精确闸门在真实库上能抓到三类差异：
// 源表独有行、归档独有行、字段不一致。
func TestIntegrationGateExact(t *testing.T) {
	db, ctx := openTestDB(t)

	tbl := setupItTable(t, db, ctx, "gate")
	arch := tbl + "_archive"
	if _, err := db.ExecContext(ctx, fmt.Sprintf("CREATE TABLE `%s` LIKE `%s`", arch, tbl)); err != nil {
		t.Fatalf("建归档表失败: %v", err)
	}
	t.Cleanup(func() { _, _ = db.ExecContext(ctx, "DROP TABLE IF EXISTS `"+arch+"`") })

	// 源表 4 行，归档表 4 行，其中：
	//   主键 1、2 一致；主键 3 源表有归档无（源表独有）；
	//   主键 4 归档有源表无（归档独有）；主键 5 两边都有但 amount 不同。
	if _, err := db.ExecContext(ctx, fmt.Sprintf(
		"INSERT INTO `%s` (id,amount,created_at) VALUES (1,10.00,'2024-01-01'),(2,20.00,'2024-01-01'),(3,30.00,'2024-01-01'),(5,50.00,'2024-01-01')", tbl)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, fmt.Sprintf(
		"INSERT INTO `%s` (id,amount,created_at) VALUES (1,10.00,'2024-01-01'),(2,20.00,'2024-01-01'),(4,40.00,'2024-01-01'),(5,99.00,'2024-01-01')", arch)); err != nil {
		t.Fatal(err)
	}

	tcfg := itTableCfg(tbl)
	tcfg.Verify.BlockSize = 10
	tcfg.Verify.BlockCountMax = 100
	out, err := RunGate(ctx, db, tcfg, 0)
	if err != nil {
		t.Fatalf("精确闸门执行失败: %v", err)
	}
	if len(out.DiffBlocks) == 0 {
		t.Fatal("应抓到差异，实际无差异块")
	}
	// 逐块汇总三类差异标志。
	var sawSrc, sawArc, sawVal bool
	for _, v := range out.DiffBlocks {
		sawSrc = sawSrc || v.SourceOnly
		sawArc = sawArc || v.ArchiveOnly
		sawVal = sawVal || v.ValueDiff
	}
	if !sawSrc || !sawArc || !sawVal {
		t.Fatalf("三类差异都应抓到，实际 src=%v arc=%v val=%v", sawSrc, sawArc, sawVal)
	}
}

// TestIntegrationDeep 验证第三档全量取证在真实库上按主键归并，能抓到字段差异与整行缺失。
func TestIntegrationDeep(t *testing.T) {
	db, ctx := openTestDB(t)

	tbl := setupItTable(t, db, ctx, "deep")
	arch := tbl + "_archive"
	if _, err := db.ExecContext(ctx, fmt.Sprintf("CREATE TABLE `%s` LIKE `%s`", arch, tbl)); err != nil {
		t.Fatalf("建归档表失败: %v", err)
	}
	t.Cleanup(func() { _, _ = db.ExecContext(ctx, "DROP TABLE IF EXISTS `"+arch+"`") })

	if _, err := db.ExecContext(ctx, fmt.Sprintf(
		"INSERT INTO `%s` (id,amount,created_at) VALUES (1,10.00,'2024-01-01'),(2,20.00,'2024-01-01'),(3,30.00,'2024-01-01')", tbl)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, fmt.Sprintf(
		"INSERT INTO `%s` (id,amount,created_at) VALUES (1,10.00,'2024-01-01'),(2,22.00,'2024-01-01'),(4,40.00,'2024-01-01')", arch)); err != nil {
		t.Fatal(err)
	}

	tcfg := itTableCfg(tbl)
	tcfg.Verify.BlockSize = 10
	tcfg.Verify.BlockCountMax = 100
	out, err := RunDeep(ctx, db, tcfg, 0, 2)
	if err != nil {
		t.Fatalf("全量取证执行失败: %v", err)
	}
	// 主键 2 字段不同、主键 3 源表独有、主键 4 归档独有，共 3 处差异。
	if len(out.Diffs) != 3 {
		t.Fatalf("应抓到 3 处差异，实际 %d: %+v", len(out.Diffs), out.Diffs)
	}
}

// TestIntegrationDoDeepDegradedPool 在真实库上验证降级分支端到端成立：
// 连接池 3 条、配置并发 4 时，DoDeep 必须收敛为 1 个 worker 并写进报告。
// 若以后有人把 worker 数改回配置值，两个 worker 各持两条连接会互等，
// 本测试会卡到上下文超时而失败——这正是补这条集成测试的目的。
func TestIntegrationDoDeepDegradedPool(t *testing.T) {
	db, ctx := openTestDB(t)

	tbl := setupItTable(t, db, ctx, "deeppool")
	arch := tbl + "_archive"
	if _, err := db.ExecContext(ctx, fmt.Sprintf("CREATE TABLE `%s` LIKE `%s`", arch, tbl)); err != nil {
		t.Fatalf("建归档表失败: %v", err)
	}
	t.Cleanup(func() { _, _ = db.ExecContext(ctx, "DROP TABLE IF EXISTS `"+arch+"`") })

	// 两侧数据一致，DoDeep 应正常完成并写出报告。
	rows := "(1,10.00,'2024-01-01'),(2,20.00,'2024-01-01'),(3,30.00,'2024-01-01')"
	if _, err := db.ExecContext(ctx, fmt.Sprintf("INSERT INTO `%s` (id,amount,created_at) VALUES %s", tbl, rows)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, fmt.Sprintf("INSERT INTO `%s` (id,amount,created_at) VALUES %s", arch, rows)); err != nil {
		t.Fatal(err)
	}

	parallel := 4
	outputDir := t.TempDir()
	cfg := &Config{
		Database:   DBConfig{MaxOpenConns: 3},
		Output:     OutputConfig{Dir: outputDir},
		Checkpoint: CheckpointCfg{Dir: t.TempDir()},
		Tuning:     VerifyTuning{DeepParallel: &parallel},
	}
	tcfg := itTableCfg(tbl)
	tcfg.Verify.BlockSize = 10
	tcfg.Verify.BlockCountMax = 100
	if err := DoDeep(ctx, db, cfg, tcfg); err != nil {
		t.Fatalf("小池降级后 DoDeep 应正常完成: %v", err)
	}

	entries, err := os.ReadDir(outputDir)
	if err != nil {
		t.Fatalf("读取报告目录失败: %v", err)
	}
	var report string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "deep_") && strings.HasSuffix(e.Name(), ".txt") {
			data, err := os.ReadFile(filepath.Join(outputDir, e.Name()))
			if err != nil {
				t.Fatalf("读取报告失败: %v", err)
			}
			report = string(data)
			break
		}
	}
	if report == "" {
		t.Fatal("应生成全量取证报告")
	}
	if !strings.Contains(report, "取证并发: 1") {
		t.Fatalf("池 3 条、配置并发 4 应收敛为 1 个 worker 并写入报告，实际: %s", report)
	}
}

// ---------------------------------------------------------------------------
// 以下用例覆盖方案第 7 节中必须连库才能验证的条目：校验范围、断点口径、
// 生成列读取校验与零容差取证。全部依赖 DB_MIGRATION_TEST_DSN，未设置时跳过。
// ---------------------------------------------------------------------------

func itFloatPtr(f float64) *float64 { return &f }

// setupItCustomTable 按给定建表语句建测试表，结束自动删除。
func setupItCustomTable(t *testing.T, db *sql.DB, ctx context.Context, prefix, ddl string) string {
	t.Helper()
	table := fmt.Sprintf("it_%s_%d", prefix, time.Now().UnixNano()%1000000000)
	drop := func(name string) { _, _ = db.ExecContext(ctx, "DROP TABLE IF EXISTS `"+name+"`") }
	drop(table)
	t.Cleanup(func() { drop(table) })
	if _, err := db.ExecContext(ctx, fmt.Sprintf(ddl, "`"+table+"`")); err != nil {
		t.Fatalf("建测试表失败: %v", err)
	}
	return table
}

func itCreateArchiveLike(t *testing.T, db *sql.DB, ctx context.Context, tbl string) string {
	t.Helper()
	arch := tbl + "_archive"
	if _, err := db.ExecContext(ctx, fmt.Sprintf("CREATE TABLE `%s` LIKE `%s`", arch, tbl)); err != nil {
		t.Fatalf("建归档表失败: %v", err)
	}
	t.Cleanup(func() { _, _ = db.ExecContext(ctx, "DROP TABLE IF EXISTS `"+arch+"`") })
	return arch
}

// TestIntegrationGateCoversSourceOnlyOutsideArchiveRange 验证方案问题一：
// 源表独有数据落在归档表范围之外时，精确闸门必须发现，不能只按归档表范围划块而漏报。
func TestIntegrationGateCoversSourceOnlyOutsideArchiveRange(t *testing.T) {
	db, ctx := openTestDB(t)

	tbl := setupItTable(t, db, ctx, "range")
	arch := itCreateArchiveLike(t, db, ctx, tbl)
	if _, err := db.ExecContext(ctx, fmt.Sprintf(
		"INSERT INTO `%s` (id,amount,created_at) VALUES (1,10.00,'2024-01-01'),(100,99.00,'2024-01-01')", tbl)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, fmt.Sprintf(
		"INSERT INTO `%s` (id,amount,created_at) VALUES (1,10.00,'2024-01-01')", arch)); err != nil {
		t.Fatal(err)
	}

	tcfg := itTableCfg(tbl)
	tcfg.Verify.BlockSize = 10
	tcfg.Verify.BlockCountMax = 100
	out, err := RunGate(ctx, db, tcfg, 0)
	if err != nil {
		t.Fatalf("精确闸门执行失败: %v", err)
	}
	var sawSrcOnly bool
	for _, v := range out.DiffBlocks {
		if v.SourceOnly {
			sawSrcOnly = true
		}
	}
	if !sawSrcOnly {
		t.Fatalf("主键 100 落在归档范围之外，必须报源表独有；实际差异块 %+v", out.DiffBlocks)
	}
}

// TestIntegrationGateArchiveEmptyStillCompares 验证归档表为空、源表仍有数据时不直接通过。
func TestIntegrationGateArchiveEmptyStillCompares(t *testing.T) {
	db, ctx := openTestDB(t)

	tbl := setupItTable(t, db, ctx, "arcempty")
	itCreateArchiveLike(t, db, ctx, tbl)
	if _, err := db.ExecContext(ctx, fmt.Sprintf(
		"INSERT INTO `%s` (id,amount,created_at) VALUES (1,10.00,'2024-01-01'),(2,20.00,'2024-01-01')", tbl)); err != nil {
		t.Fatal(err)
	}

	tcfg := itTableCfg(tbl)
	tcfg.Verify.BlockSize = 10
	tcfg.Verify.BlockCountMax = 100
	out, err := RunGate(ctx, db, tcfg, 0)
	if err != nil {
		t.Fatalf("精确闸门执行失败: %v", err)
	}
	if len(out.DiffBlocks) == 0 {
		t.Fatal("归档为空、源表有数据时不能零分块直接通过")
	}
}

// TestIntegrationDeepCoversSourceOnlyOutsideArchiveRange 验证全量取证同样按并集范围比对。
func TestIntegrationDeepCoversSourceOnlyOutsideArchiveRange(t *testing.T) {
	db, ctx := openTestDB(t)

	tbl := setupItTable(t, db, ctx, "deeprange")
	arch := itCreateArchiveLike(t, db, ctx, tbl)
	if _, err := db.ExecContext(ctx, fmt.Sprintf(
		"INSERT INTO `%s` (id,amount,created_at) VALUES (1,10.00,'2024-01-01'),(100,99.00,'2024-01-01')", tbl)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, fmt.Sprintf(
		"INSERT INTO `%s` (id,amount,created_at) VALUES (1,10.00,'2024-01-01')", arch)); err != nil {
		t.Fatal(err)
	}

	tcfg := itTableCfg(tbl)
	tcfg.Verify.BlockSize = 10
	tcfg.Verify.BlockCountMax = 100
	out, err := RunDeep(ctx, db, tcfg, 0, 1)
	if err != nil {
		t.Fatalf("全量取证执行失败: %v", err)
	}
	var sawSrcOnly bool
	for _, d := range out.Diffs {
		if d.Key == 100 && d.Kind == "源表独有" {
			sawSrcOnly = true
		}
	}
	if !sawSrcOnly {
		t.Fatalf("主键 100 应报源表独有，实际差异 %+v", out.Diffs)
	}
}

// TestIntegrationVerifyDeletedPrefixNotReported 验证方案问题三：
// 删除中断后按断点校验，不会把已删除的前段数据误报成归档独有。
func TestIntegrationVerifyDeletedPrefixNotReported(t *testing.T) {
	db, ctx := openTestDB(t)

	tbl := setupItTable(t, db, ctx, "vprefix")
	arch := itCreateArchiveLike(t, db, ctx, tbl)
	// 归档 1~10，源表只剩 6~10（已删到主键 5）。
	if _, err := db.ExecContext(ctx, fmt.Sprintf(
		"INSERT INTO `%s` (id,amount,created_at) VALUES (1,10.00,'2024-01-01'),(2,20.00,'2024-01-01'),(3,30.00,'2024-01-01'),"+
			"(4,40.00,'2024-01-01'),(5,50.00,'2024-01-01'),(6,60.00,'2024-01-01'),(7,70.00,'2024-01-01'),"+
			"(8,80.00,'2024-01-01'),(9,90.00,'2024-01-01'),(10,100.00,'2024-01-01')", arch)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, fmt.Sprintf(
		"INSERT INTO `%s` (id,amount,created_at) VALUES (6,60.00,'2024-01-01'),(7,70.00,'2024-01-01'),"+
			"(8,80.00,'2024-01-01'),(9,90.00,'2024-01-01'),(10,100.00,'2024-01-01')", tbl)); err != nil {
		t.Fatal(err)
	}

	tcfg := itTableCfg(tbl)
	tcfg.Verify.BlockSize = 10
	tcfg.Verify.BlockCountMax = 100
	out, err := RunVerifyRange(ctx, db, tcfg, 5, 1)
	if err != nil {
		t.Fatalf("断点校验执行失败: %v", err)
	}
	if !AllPassed(out.Results) {
		for _, r := range out.Results {
			if !r.Pass {
				t.Errorf("不应误报已删除的前段数据，不通过项：%s —— %s", r.Label, r.Detail)
			}
		}
		t.FailNow()
	}
}

// TestIntegrationVerifyResidualRowsExposed 验证方案 4.3.2 的非对称口径：
// 源表记录数不叠加 startKey，残留的 <= startKey 命中行必须被暴露出来。
func TestIntegrationVerifyResidualRowsExposed(t *testing.T) {
	db, ctx := openTestDB(t)

	tbl := setupItTable(t, db, ctx, "residual")
	arch := itCreateArchiveLike(t, db, ctx, tbl)
	// 归档 1~10；源表 1~10 全部还在（删除不完整，残留 <= 5 的行）。
	for _, target := range []string{tbl, arch} {
		if _, err := db.ExecContext(ctx, fmt.Sprintf(
			"INSERT INTO `%s` (id,amount,created_at) VALUES (1,10.00,'2024-01-01'),(2,20.00,'2024-01-01'),(3,30.00,'2024-01-01'),"+
				"(4,40.00,'2024-01-01'),(5,50.00,'2024-01-01'),(6,60.00,'2024-01-01'),(7,70.00,'2024-01-01'),"+
				"(8,80.00,'2024-01-01'),(9,90.00,'2024-01-01'),(10,100.00,'2024-01-01')", target)); err != nil {
			t.Fatal(err)
		}
	}

	tcfg := itTableCfg(tbl)
	tcfg.Verify.BlockSize = 10
	tcfg.Verify.BlockCountMax = 100
	out, err := RunVerifyRange(ctx, db, tcfg, 5, 1)
	if err != nil {
		t.Fatalf("断点校验执行失败: %v", err)
	}
	var countFailed bool
	for _, r := range out.Results {
		if r.Label == "记录数" && !r.Pass {
			countFailed = true
		}
	}
	if !countFailed {
		t.Fatal("源表残留的 <= startKey 命中行必须让记录数不通过，不能被 startKey 过滤掩盖")
	}
}

// TestIntegrationVerifyArchiveEmptyStillChecksBlocks 验证方案 7.1 的 verify 场景：
// 归档表为空、源表仍有命中行时，记录数必须不通过，且分块要按源表范围切出来，
// 不能因为归档表没有主键范围就零分块直接通过。
func TestIntegrationVerifyArchiveEmptyStillChecksBlocks(t *testing.T) {
	db, ctx := openTestDB(t)

	tbl := setupItTable(t, db, ctx, "varempty")
	itCreateArchiveLike(t, db, ctx, tbl)
	// 归档表不插数据；源表两个孤点主键 1 和 25，按块宽 10 会跨三块。
	if _, err := db.ExecContext(ctx, fmt.Sprintf(
		"INSERT INTO `%s` (id,amount,created_at) VALUES (1,10.00,'2024-01-01'),(25,250.00,'2024-01-01')", tbl)); err != nil {
		t.Fatal(err)
	}

	tcfg := itTableCfg(tbl)
	tcfg.Verify.BlockSize = 10
	tcfg.Verify.BlockCountMax = 100
	// 本例只观察记录数与分块计数，显式关掉抽样，避免空归档表抽样降级的无关输出。
	zero := 0
	tcfg.Verify.SampleRounds = &zero
	tcfg.Verify.SampleSize = &zero

	out, err := RunVerifyRange(ctx, db, tcfg, 0, 1)
	if err != nil {
		t.Fatalf("校验执行失败: %v", err)
	}

	var countFailed bool
	var blocks []BlockRange
	var failedBlocks int
	for _, r := range out.Results {
		if r.Label == "记录数" {
			countFailed = !r.Pass
			if !strings.Contains(r.Detail, "源=2") || !strings.Contains(r.Detail, "归档=0") {
				t.Errorf("记录数差异应写明源=2、归档=0，实际：%s", r.Detail)
			}
			continue
		}
		if !strings.HasPrefix(r.Label, "分块[") || !strings.HasSuffix(r.Label, "]计数") {
			continue
		}
		inner := strings.TrimSuffix(strings.TrimPrefix(r.Label, "分块["), "]计数")
		var lo, hi int64
		if _, err := fmt.Sscanf(inner, "%d,%d", &lo, &hi); err != nil {
			continue
		}
		blocks = append(blocks, BlockRange{Lo: lo, Hi: hi})
		if !r.Pass {
			failedBlocks++
		}
	}

	if !countFailed {
		t.Error("归档为空、源表有数据时，记录数必须不通过")
	}
	if len(blocks) == 0 {
		t.Fatal("归档为空时不能零分块通过，必须按源表范围切块")
	}
	// 主键 1 与 25 都要被分块覆盖；覆盖 25 的那一块证明上界取自源表，不是空归档表。
	for _, key := range []int64{1, 25} {
		covered := false
		for _, b := range blocks {
			if b.Lo <= key && key <= b.Hi {
				covered = true
				break
			}
		}
		if !covered {
			t.Errorf("源表主键 %d 未被任何分块覆盖，实际分块 %+v", key, blocks)
		}
	}
	if failedBlocks < 2 {
		t.Errorf("含主键 1 与 25 的两块都应不通过，实际不通过块数=%d，分块 %+v", failedBlocks, blocks)
	}
}

// TestIntegrationDeepExactIgnoresConfiguredTolerance 验证方案问题四：
// 同一处浮点差异在配置容差内时，抽样放过、全量取证必须报出。
func TestIntegrationDeepExactIgnoresConfiguredTolerance(t *testing.T) {
	db, ctx := openTestDB(t)

	tbl := setupItCustomTable(t, db, ctx, "flt", `CREATE TABLE %s (
		id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
		score DOUBLE NOT NULL
	) ENGINE=InnoDB`)
	arch := itCreateArchiveLike(t, db, ctx, tbl)
	if _, err := db.ExecContext(ctx, fmt.Sprintf("INSERT INTO `%s` (id,score) VALUES (1,1.0)", tbl)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, fmt.Sprintf("INSERT INTO `%s` (id,score) VALUES (1,1.0000001)", arch)); err != nil {
		t.Fatal(err)
	}

	tcfg := itTableCfg(tbl)
	tcfg.Verify.BlockSize = 10
	tcfg.Verify.BlockCountMax = 100
	// 故意把 DOUBLE 容差调大：抽样会放过这处差异。
	tcfg.Verify.DoubleAbsTolerance = itFloatPtr(0.001)
	tcfg.Verify.DoubleRelTolerance = itFloatPtr(0.001)

	out, err := RunDeep(ctx, db, tcfg, 0, 1)
	if err != nil {
		t.Fatalf("全量取证执行失败: %v", err)
	}
	if len(out.Diffs) != 1 || out.Diffs[0].Column != "score" {
		t.Fatalf("全量取证应按零容差报出浮点差异，得到 %+v", out.Diffs)
	}
}

// TestIntegrationGeneratedColumnCompared 验证方案 4.4.2：
// 生成列不参与写入，但必须参与读取校验；表达式不同导致计算结果不同时要能发现。
func TestIntegrationGeneratedColumnCompared(t *testing.T) {
	db, ctx := openTestDB(t)

	tbl := setupItCustomTable(t, db, ctx, "gen", `CREATE TABLE %s (
		id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
		amount DECIMAL(20,2) NOT NULL,
		calc INT AS (amount * 2) VIRTUAL
	) ENGINE=InnoDB`)
	// 归档表的生成表达式不同（amount * 3），基础列完全一致。
	arch := tbl + "_archive"
	if _, err := db.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE %s (
		id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
		amount DECIMAL(20,2) NOT NULL,
		calc INT AS (amount * 3) VIRTUAL
	) ENGINE=InnoDB`, "`"+arch+"`")); err != nil {
		t.Fatalf("建归档表失败: %v", err)
	}
	t.Cleanup(func() { _, _ = db.ExecContext(ctx, "DROP TABLE IF EXISTS `"+arch+"`") })

	for _, target := range []string{tbl, arch} {
		if _, err := db.ExecContext(ctx, fmt.Sprintf("INSERT INTO `%s` (id,amount) VALUES (1,10.00)", target)); err != nil {
			t.Fatal(err)
		}
	}

	tcfg := itTableCfg(tbl)
	tcfg.Verify.BlockSize = 10
	tcfg.Verify.BlockCountMax = 100

	gateOut, err := RunGate(ctx, db, tcfg, 0)
	if err != nil {
		t.Fatalf("精确闸门执行失败: %v", err)
	}
	var sawValueDiff bool
	for _, v := range gateOut.DiffBlocks {
		if v.ValueDiff {
			sawValueDiff = true
		}
	}
	if !sawValueDiff {
		t.Fatalf("精确闸门应发现生成列计算结果不同，实际差异块 %+v", gateOut.DiffBlocks)
	}

	deepOut, err := RunDeep(ctx, db, tcfg, 0, 1)
	if err != nil {
		t.Fatalf("全量取证执行失败: %v", err)
	}
	var sawCalc bool
	for _, d := range deepOut.Diffs {
		if d.Column == "calc" {
			sawCalc = true
		}
	}
	if !sawCalc {
		t.Fatalf("全量取证应报出生成列 calc 的差异，实际 %+v", deepOut.Diffs)
	}
}

// captureStdout 捕获 fn 执行期间写到标准输出的内容。
// 跳过提示、恢复提示都是直接 fmt.Print 到标准输出、不走返回值的，只能这样验证文案。
// fn 内不要调用 t.Fatal：会中断捕获流程并让标准输出无法恢复，错误统一由调用方在 fn 外断言。
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("创建管道失败: %v", err)
	}
	os.Stdout = w
	done := make(chan string, 1)
	go func() {
		var sb strings.Builder
		_, _ = io.Copy(&sb, r)
		done <- sb.String()
	}()
	fn()
	_ = w.Close()
	os.Stdout = orig
	out := <-done
	_ = r.Close()
	return out
}

// itPurgedConfig 准备一份"删除已完成且指纹一致"的进度与配置，返回配置供只读命令使用。
func itPurgedConfig(t *testing.T, tbl string, tcfg *TableCfg) *Config {
	t.Helper()
	dir := t.TempDir()
	cfg := &Config{
		Database:   DBConfig{MaxOpenConns: 4, MaxIdleConns: 2},
		Output:     OutputConfig{Dir: dir},
		Checkpoint: CheckpointCfg{Dir: dir},
	}
	cp := &Checkpoint{
		Fingerprint:  ConfigFingerprint(*tcfg),
		Table:        tbl,
		Stage:        "purged",
		PurgeLastKey: 2,
		PurgeDeleted: 2,
	}
	if err := SaveCheckpoint(dir, tbl, cp); err != nil {
		t.Fatalf("写进度失败: %v", err)
	}
	return cfg
}

// TestIntegrationDoVerifySkipsWhenPurged 验证方案验收第 7 条：
// 删除已完成且指纹一致时，DoVerify 必须提示并直接返回。
// 若不跳过，会拿完整归档表去比空源表，把已删除的数据整批误报成"归档独有"并返回校验未通过。
func TestIntegrationDoVerifySkipsWhenPurged(t *testing.T) {
	db, ctx := openTestDB(t)

	tbl := setupItTable(t, db, ctx, "vskip")
	arch := itCreateArchiveLike(t, db, ctx, tbl)
	// 删除已完成：源表为空，归档表仍保留全部已删数据。
	if _, err := db.ExecContext(ctx, fmt.Sprintf(
		"INSERT INTO `%s` (id,amount,created_at) VALUES (1,10.00,'2024-01-01'),(2,20.00,'2024-01-01')", arch)); err != nil {
		t.Fatal(err)
	}

	tcfg := itTableCfg(tbl)
	tcfg.Verify.BlockSize = 10
	tcfg.Verify.BlockCountMax = 100
	cfg := itPurgedConfig(t, tbl, tcfg)

	var verifyErr error
	out := captureStdout(t, func() { verifyErr = DoVerify(ctx, db, cfg, tcfg, 1) })
	if verifyErr != nil {
		t.Fatalf("删除已完成时应提示并跳过，不应生成失败结论: %v", verifyErr)
	}
	if !strings.Contains(out, "校验无需再跑") {
		t.Fatalf("跳过提示应说明校验无需再跑，得到 %q", out)
	}
}

// TestIntegrationSkipNoticeNamesActualAction 验证跳过提示里的动作名与实际命令一致：
// gate 与 deep 共用同一个起点解析函数，动作名不能写死，否则 deep 会打印"精确闸门无需再跑"。
func TestIntegrationSkipNoticeNamesActualAction(t *testing.T) {
	db, ctx := openTestDB(t)

	tbl := setupItTable(t, db, ctx, "skipname")
	itCreateArchiveLike(t, db, ctx, tbl)

	tcfg := itTableCfg(tbl)
	tcfg.Verify.BlockSize = 10
	tcfg.Verify.BlockCountMax = 100

	t.Run("gate", func(t *testing.T) {
		cfg := itPurgedConfig(t, tbl, tcfg)
		var err error
		out := captureStdout(t, func() { err = DoGate(ctx, db, cfg, tcfg) })
		if err != nil {
			t.Fatalf("删除已完成时 gate 应跳过: %v", err)
		}
		if !strings.Contains(out, "精确闸门无需再跑") {
			t.Fatalf("gate 跳过提示应为精确闸门，得到 %q", out)
		}
	})

	t.Run("deep", func(t *testing.T) {
		cfg := itPurgedConfig(t, tbl, tcfg)
		var err error
		out := captureStdout(t, func() { err = DoDeep(ctx, db, cfg, tcfg) })
		if err != nil {
			t.Fatalf("删除已完成时 deep 应跳过: %v", err)
		}
		if !strings.Contains(out, "全量取证无需再跑") {
			t.Fatalf("deep 跳过提示应为全量取证，得到 %q", out)
		}
		if strings.Contains(out, "精确闸门无需再跑") {
			t.Fatalf("deep 不得打印精确闸门的动作名，得到 %q", out)
		}
	})
}

// TestIntegrationInsertableColumnsExcludesGenerated 验证方案 4.4.2：
// 写入清单必须继续排除生成列（MySQL 不允许显式写入生成列），读取清单则纳入。
func TestIntegrationInsertableColumnsExcludesGenerated(t *testing.T) {
	db, ctx := openTestDB(t)

	tbl := setupItCustomTable(t, db, ctx, "insertable", `CREATE TABLE %s (
		id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
		amount DECIMAL(20,2) NOT NULL,
		calc INT AS (amount * 2) VIRTUAL,
		calc2 INT AS (amount * 3) STORED
	) ENGINE=InnoDB`)

	got, err := insertableColumns(ctx, db, tbl)
	if err != nil {
		t.Fatalf("读取可插入列失败: %v", err)
	}
	want := []string{"`id`", "`amount`"}
	if len(got) != len(want) {
		t.Fatalf("可插入列应为 %v，得到 %v", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("可插入列应为 %v，得到 %v", want, got)
		}
	}
	// 反向确认：读取清单必须包含生成列，否则生成列的最终计算结果无人校验。
	// sampleColumns 返回的是带反引号的列名（用于拼 SQL），比较前先还原成裸列名。
	cols, _, err := sampleColumns(ctx, db, tbl)
	if err != nil {
		t.Fatalf("读取抽样列失败: %v", err)
	}
	var sawVirtual, sawStored bool
	for _, c := range unquoteColumns(cols) {
		if c == "calc" {
			sawVirtual = true
		}
		if c == "calc2" {
			sawStored = true
		}
	}
	if !sawVirtual || !sawStored {
		t.Fatalf("读取清单应包含虚拟与存储生成列，得到 %v", cols)
	}
}
