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
