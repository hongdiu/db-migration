// 轻量数据迁移归档工具入口。
//
// 四个动作：
//   - migrate：全表模式改名归档；条件模式分批搬到归档表（默认不删源）。
//   - verify ：独立校验，产出复查 SQL（写文件 + 打控制台），只读不删。抽样种子每次不同。
//   - sample ：独立随机抽样逐字段比对，每次执行换种子，可反复执行扩大抽查面；只读不删。
//   - purge  ：删除源数据，内部强制先校验，通过后才按已校验主键清单分批删；
//     删除前强制跑生产预检（一票否决 + 人工确认文件），不可 -force 绕过。
//   - preflight：生产预检，只读不删。自动核对数据库事实（表结构/外键/触发器/索引/配置
//     覆盖面/进度指纹），必须人工核实的项生成确认清单与确认文件模板，出报告。
//
// 用法：
//
//	dbmigration-lite -config config.yaml -action migrate
//	dbmigration-lite -config config.yaml -action verify
//	dbmigration-lite -config config.yaml -action sample
//	dbmigration-lite -config config.yaml -action sample -seed 12345   # 指定种子便于复现
//	dbmigration-lite -config config.yaml -action purge
//	dbmigration-lite -config config.yaml -action preflight -table <源表>   # 生产预检
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"
)

// errActionNotApplicable 表示该表的模式不适用当前动作（例如对全表模式跑 verify）。
// 多表配置下遇到它只跳过这张表，不当作失败，避免一张表阻断整批处理。
var errActionNotApplicable = errors.New("动作不适用于该表的模式")

// ResolveSampleSeed 把命令行种子参数解析成实际种子。
// requested<0 表示自动，用 auto 值（纳秒时间戳）；>=0 则用指定值，便于复现。
func ResolveSampleSeed(requested, auto int64) int64 {
	if requested < 0 {
		return auto
	}
	return requested
}

// SampleSeedNotice 生成动作开始时的种子提示行。
// 三个校验类动作统一打印，purge 成功路径也能从日志里留下种子便于复现。
func SampleSeedNotice(table string, seed int64) string {
	return fmt.Sprintf("表 %s 本次抽样种子: %d（加 -seed %d 可复现本轮抽样）", table, seed, seed)
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "错误: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	configPath := flag.String("config", "config.yaml", "配置文件路径")
	action := flag.String("action", "", "动作：migrate | verify | sample | gate | deep | purge | preflight")
	onlyTable := flag.String("table", "", "只处理指定表（可选，默认处理配置里的全部表）")
	seed := flag.Int64("seed", -1, "抽样种子（verify/sample/purge 通用）：不指定则每次取当前时间戳，指定则固定便于复现")
	force := flag.Bool("force", false, "放行默认被拒绝的危险操作（条件模式源表带不含主键列的唯一索引、全表模式源表带触发器/外键/非主键自增列、purge 关闭抽样）；仅在明确知情时使用。放行会记入断点目录的审计文件，续跑仍需再次显式放行")
	flag.Parse()

	switch *action {
	case "migrate", "verify", "sample", "gate", "deep", "purge", "preflight":
	default:
		return fmt.Errorf("-action 必须是 migrate、verify、sample、gate、deep、purge 或 preflight")
	}
	// -1 表示自动种子：纳秒时间戳保证连续执行也抽到不同的行。
	sampleSeed := ResolveSampleSeed(*seed, time.Now().UnixNano())
	cfg, err := LoadConfig(*configPath)
	if err != nil {
		return err
	}
	db, err := OpenDB(cfg.Database)
	if err != nil {
		return err
	}
	defer db.Close()

	// 精确闸门与全量取证是重活，配了只读副本就走副本。
	// 只在需要这两档动作时打开，避免日常 migrate/verify 也多占一个连接。
	needsVerifyDB := *action == "gate" || *action == "deep" || *action == "purge"
	if needsVerifyDB && cfg.Database.VerifyDSN != "" {
		verifyCfg := cfg.Database
		verifyCfg.DSN = cfg.Database.VerifyDSN
		verifyDB, err := OpenDB(verifyCfg)
		if err != nil {
			return fmt.Errorf("连接只读副本失败: %w", err)
		}
		defer verifyDB.Close()
		cfg.RuntimeVerifyDB = verifyDB
		fmt.Println("精确校验使用只读副本。")
	}

	ctx := context.Background()
	tables := selectTables(cfg.Tables, *onlyTable)
	if len(tables) == 0 {
		return fmt.Errorf("没有匹配的表（指定表名: %q）", *onlyTable)
	}

	skipped := 0
	for i := range tables {
		t := &tables[i]
		fmt.Printf("=== 表 %s，模式 %s，动作 %s ===\n", t.Name, t.Mode, *action)
		if err := processTable(ctx, db, cfg, t, *action, sampleSeed, *force); err != nil {
			// 模式与动作不匹配不算失败：一个配置里常混着全表归档和条件迁移两类表，
			// 跑 verify 时全表模式那几张跳过即可，不能让整批处理中断。
			if errors.Is(err, errActionNotApplicable) {
				// 显式 -table 指定了这张表却给了不适用的动作，属于操作失误：
				// 必须报错退出，不能像批量模式那样静默跳过并返回 0。
				if *onlyTable != "" {
					return fmt.Errorf("表 %s 处理失败: %w", t.Name, err)
				}
				fmt.Printf("跳过: %v\n\n", err)
				skipped++
				continue
			}
			return fmt.Errorf("表 %s 处理失败: %w", t.Name, err)
		}
	}
	if skipped > 0 {
		fmt.Printf("全部完成（其中 %d 张表因模式不适用被跳过）。\n", skipped)
		return nil
	}
	fmt.Println("全部完成。")
	return nil
}

func selectTables(tables []TableCfg, only string) []TableCfg {
	if only == "" {
		return tables
	}
	for _, t := range tables {
		if t.Name == only {
			return []TableCfg{t}
		}
	}
	return nil
}

func processTable(ctx context.Context, db *sql.DB, cfg *Config, t *TableCfg, action string, sampleSeed int64, force bool) error {
	switch t.Mode {
	case ModeFullTable:
		switch action {
		case "migrate":
			return RunFullTable(ctx, db, cfg, t, force)
		case "preflight":
			// 全表模式是原子改名，不走删除逻辑；预检只报告与改名相关的风险，
			// 改名副作用由 migrate 的 -force 语义处置，这里不强制确认文件。
			return RunPreflightFullTableAction(ctx, db, cfg, t)
		case "verify", "sample", "gate", "deep", "purge":
			return fmt.Errorf("%w: 全表模式是原子改名，没有搬运和删除，不需要该校验动作；请用 -action migrate", errActionNotApplicable)
		}
	case ModeConditional:
		// 校验类动作一开始就打印种子；purge 成功路径不输出复查 SQL，靠这行留下记录。
		if action == "verify" || action == "sample" || action == "purge" {
			fmt.Println(SampleSeedNotice(t.Name, sampleSeed))
		}
		switch action {
		case "migrate":
			// 条件模式搬运：探测主键与列，读取进度后分批搬运。
			pk, err := probePrimaryKey(ctx, db, t.Name)
			if err != nil {
				return err
			}
			keyCol, err := judgePrimaryKeyUsable(t.KeyColumn, pk)
			if err != nil {
				return err
			}
			// 主键为正预检：游标从 0 开始、按 key > lastKey 推进，主键为 0 或负数的行永远搬不到。
			// 放在建归档表之前，拒绝时不会留下一张空表。
			nonPositive, err := hasNonPositiveKey(ctx, db, t.Name, t.Condition, keyCol)
			if err != nil {
				return err
			}
			if err := JudgeNonPositiveKey(nonPositive, t.Name, keyCol); err != nil {
				return err
			}
			columns, err := insertableColumns(ctx, db, t.Name)
			if err != nil {
				return err
			}
			// 唯一索引预检：搬运用 ON DUPLICATE KEY UPDATE，它在任何唯一索引冲突时都会触发；
			// 不含主键列的唯一索引可能让写入整行改写归档表里的另一行（连主键一起改）。
			// 包含主键列的索引只会命中同一行，不算风险。行数与汇总校验都发现不了这类错位。
			// 放在建归档表之前，拒绝时不会留下一张空表。
			srcIndexes, err := tableIndexes(ctx, db, t.Name)
			if err != nil {
				return fmt.Errorf("读取源表索引失败: %w", err)
			}
			fingerprint := ConfigFingerprint(*t)
			if idxErr := judgeUpsertUniqueIndexes(t.Name, srcIndexes, keyCol); idxErr != nil {
				if !force {
					if notice := ForceAuditNoticeFrom(cfg.Checkpoint.Dir, t.Name, ForceSceneUniqueIndex, fingerprint); notice != "" {
						fmt.Println(notice)
					}
					return idxErr
				}
				if err := RecordForce(cfg.Checkpoint.Dir, t.Name, ForceSceneUniqueIndex, fingerprint, time.Now()); err != nil {
					return err
				}
				fmt.Printf("警告: %v\n已按 -force 继续：若搬运期间唯一键被改值或复用，归档表会出现整行错位，且行数校验发现不了。\n", idxErr)
			}
			// 归档表不存在则按源表结构创建；已存在则复用（幂等搬运可续跑）。
			archiveExists, err := tableExists(ctx, db, t.ArchiveTable)
			if err != nil {
				return err
			}
			if !archiveExists {
				if _, err := db.ExecContext(ctx, BuildCreateEmptyTable(t.Name, t.ArchiveTable)); err != nil {
					return fmt.Errorf("创建归档表失败: %w", err)
				}
			} else {
				// 复用已有归档表（中断续跑场景）：它必须是源表结构的副本，
				// 否则写入会被数据库静默转换，校验又用同一套转换规则比对，可能一路"通过"。
				srcCols, err := tableColumns(ctx, db, t.Name)
				if err != nil {
					return err
				}
				arcCols, err := tableColumns(ctx, db, t.ArchiveTable)
				if err != nil {
					return err
				}
				arcIdx, err := tableIndexes(ctx, db, t.ArchiveTable)
				if err != nil {
					return err
				}
				if err := CompareTableStructure(t.Name, t.ArchiveTable, srcCols, arcCols, srcIndexes, arcIdx); err != nil {
					return err
				}
				fmt.Printf("归档表 %s 已存在，结构校验通过，按已有进度继续。\n", t.ArchiveTable)
			}
			// 校验字段配置在搬运前就验证，避免跑完才发现字段不存在。
			if _, err := buildReviewFields(ctx, db, t.Name, t.Verify.NumericFields); err != nil {
				return err
			}
			cp, err := LoadCheckpoint(cfg.Checkpoint.Dir, t.Name)
			if err != nil {
				return err
			}
			if err := JudgeCheckpointResumable(cp, ConfigFingerprint(*t)); err != nil {
				return err
			}
			// 命中总数提前到搬运前查一次：既作为进度条分母，也用于结尾核对，
			// 避免为了显示进度额外多查一次大表。
			srcCount, err := countRows(ctx, db, t.Name, t.Condition)
			if err != nil {
				return fmt.Errorf("统计源表命中行数失败: %w", err)
			}
			fmt.Printf("表 %s 开始搬运：命中 %d 行，每批 %d 行。\n", t.Name, srcCount, t.BatchSize)
			if err := RunCopy(ctx, db, cfg, t, keyCol, columns, cp, srcCount); err != nil {
				return err
			}
			// 循环退出只代表游标走到头，必须立刻核对行数，避免把漏搬当成搬运完成。
			archiveCount, err := countRows(ctx, db, t.ArchiveTable, "")
			if err != nil {
				return fmt.Errorf("核对归档表行数失败: %w", err)
			}
			if err := JudgeCopyCounts(srcCount, archiveCount); err != nil {
				return err
			}
			fmt.Printf("表 %s 搬运完成（源表命中 %d 行，归档表 %d 行），请执行 -action verify 复核。\n", t.Name, srcCount, archiveCount)
			return nil
		case "verify":
			return DoVerify(ctx, db, cfg, t, sampleSeed)
		case "sample":
			return DoSample(ctx, db, cfg, t, sampleSeed)
		case "gate":
			return DoGate(ctx, pickVerifyDB(cfg, db), cfg, t)
		case "deep":
			return DoDeep(ctx, pickVerifyDB(cfg, db), cfg, t)
		case "preflight":
			return RunPreflightAction(ctx, db, cfg, t)
		case "purge":
			return RunPurge(ctx, db, cfg, t, sampleSeed, force)
		}
	}
	return fmt.Errorf("未知的模式或动作组合: mode=%s action=%s（sample 仅支持 conditional 模式）", t.Mode, action)
}
