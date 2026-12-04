// 第三档：客户端全量并行取证（deep）。
//
// 与抽样（第一档）和数据库端闸门（第二档）不同，这一档把两侧数据全量读进程序、
// 按主键归并、逐字段比对，用于真出差异时定位到具体行和列。代价最高（5–45 分钟），
// 只在取证与上线终验时使用。
//
// 归并要求两侧按主键升序。本文件把"归并比对"做成纯函数，输入是两条已排序的
// 行游标，输出差异列表；执行层负责按块并行、流式喂入，内存里只留当前比较的两行。
package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// KeyedRow 是一行按主键读出的数据：主键值 + 列名到值的映射（保留 NULL 语义）。
type KeyedRow struct {
	Key  int64
	Cols map[string]NumericValue
}

// RowCursor 是一条按主键升序的行游标。Next 返回 (行, 是否有行, 错误)。
// 用接口是为了让归并比对能脱离数据库单测：测试里喂两个切片游标即可。
type RowCursor interface {
	Next() (KeyedRow, bool, error)
	Close() error
}

// sliceCursor 把切片包装成游标，供单测使用。
type sliceCursor struct {
	rows []KeyedRow
	pos  int
}

func (c *sliceCursor) Next() (KeyedRow, bool, error) {
	if c.pos >= len(c.rows) {
		return KeyedRow{}, false, nil
	}
	r := c.rows[c.pos]
	c.pos++
	return r, true, nil
}

func (c *sliceCursor) Close() error { return nil }

// DeepDiff 是归并比对发现的一处差异。
type DeepDiff struct {
	Key    int64
	Kind   string // "源表独有" / "归档独有" / "字段不同"
	Column string // 字段不同时为列名，整行缺失时为空
	Src    string
	Dst    string
	Reason string
}

// deepDiffFromRowDiff 把逐字段比对的差异转成归并差异。
func deepDiffFromRowDiff(d RowDiff) DeepDiff {
	return DeepDiff{Key: d.Key, Kind: "字段不同", Column: d.Column, Src: d.Src, Dst: d.Dst, Reason: d.Reason}
}

// nextRow 安全地推进游标，统一处理错误。
func nextRow(c RowCursor) (KeyedRow, bool, error) {
	r, ok, err := c.Next()
	if err != nil {
		return KeyedRow{}, false, err
	}
	return r, ok, nil
}

// DeepDiffMax 是单次全量取证保留的差异明细上限，写死不进配置（避免让表配置指纹随它变动）。
// 归档表配错（例如把整库另一张大表配成归档表）时差异可能达到数百万条，无界追加会把内存吃满。
// 截断只限制明细条数；"是否存在差异"的结论由第一条差异即可确定，不受影响。
const DeepDiffMax = 10000

// rowCompareFunc 是单行逐字段比对函数的签名。
// 抽样口径（带容差）与全量取证口径（零容差）只在浮点阈值上不同，归并逻辑完全一致，
// 所以归并函数接收比对函数而不是自己写死容差。
type rowCompareFunc func(key int64, columns []string, kinds map[string]NumericKind, srcRow, dstRow map[string]NumericValue) []RowDiff

// MergeCompareRows 归并比对两条按主键升序的游标，差异明细最多保留 DeepDiffMax 条。
// 两侧主键相同则逐字段比（复用抽样口径 CompareSampledRow）；
// 一侧多出的主键报整行缺失；另一侧耗尽后剩余行全部报缺失。
func MergeCompareRows(src, dst RowCursor, columns []string, kinds map[string]NumericKind, tols Tolerances) ([]DeepDiff, error) {
	diffs, _, err := MergeCompareRowsCapped(src, dst, columns, kinds, tols, DeepDiffMax)
	return diffs, err
}

// MergeCompareRowsCapped 是带差异明细上限的归并比对，使用抽样口径（带配置容差）。
// truncated 为 true 表示差异触及上限，后续差异不再写入明细；两侧游标仍会完整走完。
func MergeCompareRowsCapped(src, dst RowCursor, columns []string, kinds map[string]NumericKind, tols Tolerances, maxDiffs int) ([]DeepDiff, bool, error) {
	compare := func(key int64, cols []string, k map[string]NumericKind, s, d map[string]NumericValue) []RowDiff {
		return CompareSampledRow(key, cols, k, s, d, tols)
	}
	return mergeCompareRows(src, dst, columns, kinds, compare, maxDiffs)
}

// MergeCompareRowsExact 是全量取证专用的零容差归并比对。
// deep 的定位是"全量逐字段精确取证"：浮点列也不使用配置容差，
// 否则配置里调大的容差会让真实差异被放过。归并逻辑与 MergeCompareRows 完全一致。
func MergeCompareRowsExact(src, dst RowCursor, columns []string, kinds map[string]NumericKind) ([]DeepDiff, bool, error) {
	return mergeCompareRows(src, dst, columns, kinds, CompareExactRow, DeepDiffMax)
}

// mergeCompareRows 是归并比对的主体，compare 决定单行用哪套浮点口径。
func mergeCompareRows(src, dst RowCursor, columns []string, kinds map[string]NumericKind, compare rowCompareFunc, maxDiffs int) ([]DeepDiff, bool, error) {
	if maxDiffs <= 0 {
		maxDiffs = DeepDiffMax
	}
	var diffs []DeepDiff
	truncated := false
	addDiff := func(d DeepDiff) {
		if len(diffs) >= maxDiffs {
			truncated = true
			return
		}
		diffs = append(diffs, d)
	}

	sRow, sOK, err := nextRow(src)
	if err != nil {
		return nil, false, fmt.Errorf("读取源表行失败: %w", err)
	}
	dRow, dOK, err := nextRow(dst)
	if err != nil {
		return nil, false, fmt.Errorf("读取归档表行失败: %w", err)
	}

	for sOK && dOK {
		switch {
		case sRow.Key == dRow.Key:
			rowDiffs := compare(sRow.Key, columns, kinds, sRow.Cols, dRow.Cols)
			for _, d := range rowDiffs {
				addDiff(deepDiffFromRowDiff(d))
			}
			sRow, sOK, err = nextRow(src)
			if err != nil {
				return nil, false, fmt.Errorf("读取源表行失败: %w", err)
			}
			dRow, dOK, err = nextRow(dst)
			if err != nil {
				return nil, false, fmt.Errorf("读取归档表行失败: %w", err)
			}
		case sRow.Key < dRow.Key:
			// 源表游标的主键更小，说明这条只在源表有、归档表没有（搬运遗漏）。
			addDiff(DeepDiff{Key: sRow.Key, Kind: "源表独有", Reason: "主键在归档表中不存在（搬运遗漏）"})
			sRow, sOK, err = nextRow(src)
			if err != nil {
				return nil, false, fmt.Errorf("读取源表行失败: %w", err)
			}
		default:
			// 归档表游标的主键更小，说明这条只在归档表有、源表没有（可能已删除）。
			addDiff(DeepDiff{Key: dRow.Key, Kind: "归档独有", Reason: "主键在源表中不存在（可能已被删除）"})
			dRow, dOK, err = nextRow(dst)
			if err != nil {
				return nil, false, fmt.Errorf("读取归档表行失败: %w", err)
			}
		}
	}
	for sOK {
		// 源表剩余行归档表都没有。
		addDiff(DeepDiff{Key: sRow.Key, Kind: "源表独有", Reason: "主键在归档表中不存在（搬运遗漏）"})
		sRow, sOK, err = nextRow(src)
		if err != nil {
			return nil, false, fmt.Errorf("读取源表行失败: %w", err)
		}
	}
	for dOK {
		// 归档表剩余行源表都没有。
		addDiff(DeepDiff{Key: dRow.Key, Kind: "归档独有", Reason: "主键在源表中不存在（可能已被删除）"})
		dRow, dOK, err = nextRow(dst)
		if err != nil {
			return nil, false, fmt.Errorf("读取归档表行失败: %w", err)
		}
	}
	return diffs, truncated, nil
}

// sqlRowCursor 把 database/sql 的查询结果包装成按主键升序的行游标。
// 逐行 Scan，内存里只留当前一行；调用方负责按主键范围与排序生成查询。
type sqlRowCursor struct {
	rows    *sql.Rows
	columns []string // 裸列名（不带反引号），与扫描顺序一致
}

func (c *sqlRowCursor) Next() (KeyedRow, bool, error) {
	if !c.rows.Next() {
		return KeyedRow{}, false, c.rows.Err()
	}
	vals := make([]sql.NullString, len(c.columns))
	ptrs := make([]any, len(vals))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	if err := c.rows.Scan(ptrs...); err != nil {
		return KeyedRow{}, false, err
	}
	row := KeyedRow{Cols: make(map[string]NumericValue, len(c.columns))}
	for i, col := range c.columns {
		if vals[i].Valid {
			row.Cols[col] = TextValue(vals[i].String)
		} else {
			row.Cols[col] = NullValue()
		}
	}
	// 主键列在扫描列表首位，单独取出来用于归并。
	if len(vals) > 0 && vals[0].Valid {
		var key int64
		if _, err := fmt.Sscan(vals[0].String, &key); err != nil {
			return KeyedRow{}, false, fmt.Errorf("主键 %q 不是整数: %w", vals[0].String, err)
		}
		row.Key = key
	}
	return row, true, nil
}

func (c *sqlRowCursor) Close() error { return c.rows.Close() }

// DeepOutcome 是全量取证的结果。
type DeepOutcome struct {
	Diffs     []DeepDiff
	Blocks    int
	Workers   int  // 实际启动的并发 worker 数（连接池收敛后的值），写进报告便于核对
	Truncated bool // 差异明细达到上限被截断；"是否有差异"的结论不受影响
}

// RunDeepBlock 比对单个分块：两侧各开一条有序游标，归并比对。
func RunDeepBlock(ctx context.Context, db *sql.DB, t *TableCfg, keyCol string, columns []string, kinds map[string]NumericKind, block BlockRange, startKey int64) ([]DeepDiff, bool, error) {
	colList := strings.Join(append([]string{qIdent(keyCol)}, columns...), ",")

	srcWhere := gateKeyRangeSQL(keyCol, block, startKey)
	if t.Condition != "" {
		srcWhere = "(" + t.Condition + ") AND " + srcWhere
	}
	srcSQL := fmt.Sprintf("SELECT %s FROM %s WHERE %s ORDER BY %s", colList, qIdent(t.Name), srcWhere, qIdent(keyCol))
	srcRows, err := db.QueryContext(ctx, srcSQL)
	if err != nil {
		return nil, false, fmt.Errorf("读取源表分块失败: %w", err)
	}
	defer srcRows.Close()

	arcSQL := fmt.Sprintf("SELECT %s FROM %s WHERE %s ORDER BY %s", colList, qIdent(t.ArchiveTable), gateKeyRangeSQL(keyCol, block, startKey), qIdent(keyCol))
	arcRows, err := db.QueryContext(ctx, arcSQL)
	if err != nil {
		return nil, false, fmt.Errorf("读取归档表分块失败: %w", err)
	}
	defer arcRows.Close()

	srcCursor := &sqlRowCursor{rows: srcRows, columns: append([]string{keyCol}, columns...)}
	arcCursor := &sqlRowCursor{rows: arcRows, columns: append([]string{keyCol}, columns...)}
	// 全量取证用零容差口径：浮点列也不读取配置容差，与"逐字段精确取证"的定位一致。
	return MergeCompareRowsExact(srcCursor, arcCursor, columns, kinds)
}

// appendCappedDiffs 把单块比对结果并入汇总，明细总量不超过 DeepDiffMax。
// 截断有两个独立来源：单块归并触及上限（blockTruncated）、全局明细已满仍有新差异。
// 抽成纯函数是为了让"恰好上限"这类边界能被逐条测试，而不是埋在并发 worker 里。
func appendCappedDiffs(out *DeepOutcome, diffs []DeepDiff, blockTruncated bool) {
	if blockTruncated {
		out.Truncated = true
	}
	if len(diffs) == 0 {
		return
	}
	remaining := DeepDiffMax - len(out.Diffs)
	if remaining <= 0 {
		// 明细已满却还有新差异未写入，必须标注，否则报告会让人以为差异已列全。
		out.Truncated = true
		return
	}
	if len(diffs) > remaining {
		out.Diffs = append(out.Diffs, diffs[:remaining]...)
		out.Truncated = true
		return
	}
	out.Diffs = append(out.Diffs, diffs...)
}

// RunDeep 执行全量取证：按分块并行比对，汇总差异。
// 并发数由调用方传入（已在上限内），每块独占两条数据库连接。
func RunDeep(ctx context.Context, db *sql.DB, t *TableCfg, startKey, parallel int64) (*DeepOutcome, error) {
	pk, err := probePrimaryKey(ctx, db, t.Name)
	if err != nil {
		return nil, err
	}
	keyCol, err := judgePrimaryKeyUsable(t.KeyColumn, pk)
	if err != nil {
		return nil, err
	}
	columns, kinds, err := sampleColumns(ctx, db, t.Name)
	if err != nil {
		return nil, err
	}

	// 比对范围由源表与归档表共同确定，理由同 RunGate：只按归档表划范围会漏掉源表独有数据。
	kr, err := EffectiveKeyRange(ctx, db, t, keyCol, startKey)
	if err != nil {
		return nil, err
	}
	out := &DeepOutcome{}
	if !kr.Valid {
		return out, nil
	}
	blockSize := FitBlockSize(kr.Lo, kr.Hi, t.Verify.BlockSize, t.Verify.BlockCountMax)
	blocks := MakeBlocks(kr.Lo, kr.Hi, blockSize)
	out.Blocks = len(blocks)

	started := time.Now()
	lastPercent := -1

	var mu sync.Mutex
	jobs := make(chan BlockRange)
	var wg sync.WaitGroup
	var firstErr error
	doneBlocks := 0
	workers := int(parallel)
	out.Workers = workers

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for block := range jobs {
				diffs, blockTruncated, err := RunDeepBlock(ctx, db, t, keyCol, unquoteColumns(columns), kinds, block, startKey)
				mu.Lock()
				if err != nil && firstErr == nil {
					firstErr = err
				}
				// 单块上限之外还要卡全局上限：100 块各带上限条明细仍会吃满内存。
				appendCappedDiffs(out, diffs, blockTruncated)
				doneBlocks++
				if pct := ProgressPercent(int64(doneBlocks), int64(len(blocks))); pct != lastPercent || doneBlocks == len(blocks) {
					fmt.Print("\r" + BuildDeepProgressLine(doneBlocks, len(blocks), time.Since(started)))
					lastPercent = pct
				}
				mu.Unlock()
			}
		}()
	}
	fmt.Print("\r" + BuildDeepProgressLine(0, len(blocks), 0))
	for _, block := range blocks {
		jobs <- block
	}
	close(jobs)
	wg.Wait()
	fmt.Println()

	if firstErr != nil {
		return nil, firstErr
	}
	fmt.Printf("全量取证完成：%d 块，用时 %s，发现 %d 处差异。\n", len(blocks), FormatDuration(time.Since(started)), len(out.Diffs))
	return out, nil
}

// BuildDeepProgressLine 生成全量取证进度行。
func BuildDeepProgressLine(done, total int, elapsed time.Duration) string {
	pct := ProgressPercent(int64(done), int64(total))
	return fmt.Sprintf("全量取证进度: %s %3d%%  %s / %s 块  用时 %s",
		FormatProgressBar(pct, 24), pct, FormatCount(int64(done)), FormatCount(int64(total)), FormatDuration(elapsed))
}

// FormatDeepReport 生成全量取证的差异报告文本。
// 差异可能成千上万行，控制台只给汇总，明细写进独立文件供排查。
func FormatDeepReport(table, archive string, out *DeepOutcome) string {
	var sb strings.Builder
	sb.WriteString("全量取证差异报告\n")
	sb.WriteString(fmt.Sprintf("生成时间: %s\n", time.Now().Format("2006-01-02 15:04:05")))
	sb.WriteString(fmt.Sprintf("源表: %s    归档表: %s\n", table, archive))
	sb.WriteString(fmt.Sprintf("比对分块: %d    差异总数: %d    取证并发: %d\n", out.Blocks, len(out.Diffs), out.Workers))
	if out.Truncated {
		sb.WriteString(fmt.Sprintf("注意：差异明细已达上限 %d 条并截断，实际差异可能更多；请修正归档表配置后重跑。\n", DeepDiffMax))
	}
	sb.WriteString("\n")
	for _, d := range out.Diffs {
		if d.Column == "" {
			sb.WriteString(fmt.Sprintf("主键 %d：%s（%s）\n", d.Key, d.Kind, d.Reason))
		} else {
			sb.WriteString(fmt.Sprintf("主键 %d 字段 %s：源=%s 目标=%s（%s）\n", d.Key, d.Column, d.Src, d.Dst, d.Reason))
		}
	}
	return sb.String()
}

// resolveDeepWorkers 决定全量取证实际使用的 worker 数，并返回需要打印的降级提示。
// 纯函数：不碰数据库、不做输出，便于把"池子过小报错 / 并发降级提示 / 实际 worker 数"
// 三条分支逐条测到，避免 DoDeep 里的判断在后续改动中被无声回退。
func resolveDeepWorkers(cfg *Config) (workers int, notice string, err error) {
	maxOpen := cfg.Database.MaxOpenConns
	if maxOpen < 2 {
		return 0, "", fmt.Errorf("database.max_open_conns 当前为 %d；全量取证至少需要 2 条连接（每个 worker 同时持有源表与归档表两条连接），请调大连接池后重试", maxOpen)
	}
	configured := cfg.Tuning.Parallel()
	workers = cfg.Tuning.EffectiveParallel(maxOpen)
	if workers < 1 {
		workers = 1
	}
	if workers != configured {
		notice = fmt.Sprintf("提示: 连接池 %d 条，全量取证并发由 %d 降为 %d（每个 worker 需 2 条连接）；如需更高并发请调大 database.max_open_conns。\n",
			maxOpen, configured, workers)
	}
	return workers, notice, nil
}

// DoDeep 执行第三档全量取证动作：探测主键、算起点、按块并行比对、出差异报告。
func DoDeep(ctx context.Context, db *sql.DB, cfg *Config, t *TableCfg) error {
	pk, err := probePrimaryKey(ctx, db, t.Name)
	if err != nil {
		return err
	}
	keyCol, err := judgePrimaryKeyUsable(t.KeyColumn, pk)
	if err != nil {
		return err
	}
	startKey, skip, err := gateStartKey(ctx, db, cfg, t, keyCol, "全量取证")
	if err != nil {
		return err
	}
	if skip {
		return nil
	}
	if startKey > 0 {
		fmt.Printf("表 %s 已有删除进度，全量取证只对主键大于 %d 的部分比对。\n", t.Name, startKey)
	}
	workers, notice, err := resolveDeepWorkers(cfg)
	if err != nil {
		return err
	}
	if notice != "" {
		fmt.Print(notice)
	}
	out, err := RunDeep(ctx, db, t, startKey, int64(workers))
	if err != nil {
		return err
	}
	report := FormatDeepReport(t.Name, t.ArchiveTable, out)
	path, werr := OutputDeepReport(cfg.Output.Dir, t.Name, report, time.Now())
	if werr != nil {
		return werr
	}
	fmt.Printf("表 %s 全量取证报告: %s\n", t.Name, path)
	if len(out.Diffs) > 0 {
		return fmt.Errorf("全量取证发现 %d 处差异，详见报告 %s；源表未做任何改动", len(out.Diffs), path)
	}
	return nil
}

// OutputDeepReport 写差异报告文件，时间戳精确到毫秒，反复执行不覆盖。
func OutputDeepReport(outputDir, table string, report string, at time.Time) (string, error) {
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return "", fmt.Errorf("创建输出目录失败: %w", err)
	}
	name := fmt.Sprintf("deep_%s_%s.txt", safeFileComponent(table), fileStamp(at))
	path := filepath.Join(outputDir, name)
	if err := os.WriteFile(path, []byte(report), reportFileMode); err != nil {
		return "", fmt.Errorf("写全量取证报告失败: %w", err)
	}
	return path, nil
}
