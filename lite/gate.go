// 第二档：数据库端精确闸门（gate）。
//
// 做法：按主键分块，让数据库自己在内部做空值安全的全列比对，只把"哪一块对不上"
// 报回来，程序不接收任何数据行。这绕开了全量拉取时最贵的字段转换开销。
//
// 每块跑三类查询，分别覆盖三种不一致：
//  1. 源表独有行：源表在比对域内有、归档表却找不到对应主键（搬运遗漏）；
//  2. 归档独有行：归档表在比对域内有、源表却找不到（或不再满足条件）；
//  3. 字段不一致：两边主键都在，但有列的值对不上。
//
// 全列比对用 MySQL 的空值安全等于（<=>）：空值对空值判等，不会出现普通等号
// 因空值而漏判的情况。文本列额外用 BINARY 逐字节比较，绕开排序规则导致的
// "大小写不同却被判相等"漏检。
//
// 比对域受删除进度限制：只比主键大于 startKey 的部分。续删时源表前半段已删，
// 归档表还留着，若不限制就会把已删部分全报成"归档独有"。
package main

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// GateColumn 是参与空值安全比较的一列。
type GateColumn struct {
	Name       string // 裸列名（不带反引号）
	NeedBinary bool   // 文本/非数值列用 BINARY 逐字节比较，避免排序规则漏检
}

// buildGateColumns 从列元数据构造参与比较的列。
// 跳过生成列（两侧都不能显式写入，结构校验已保证一致）与主键列（JOIN 条件已覆盖）。
func buildGateColumns(cols []ColumnMeta, keyCol string) []GateColumn {
	var out []GateColumn
	for _, c := range cols {
		if isGeneratedColumn(c.Extra) {
			continue
		}
		if strings.EqualFold(c.Name, keyCol) {
			continue
		}
		out = append(out, GateColumn{
			Name:       c.Name,
			NeedBinary: NumericKindFromDBType(c.DataType) == NumericNone,
		})
	}
	return out
}

// gateCompareExpr 生成一列的空值安全比较表达式。
// 数值列直接用 <=>，文本列用 BINARY <=> BINARY 逐字节比较。
func gateCompareExpr(col GateColumn, leftAlias, rightAlias string) string {
	left := leftAlias + "." + qIdent(col.Name)
	right := rightAlias + "." + qIdent(col.Name)
	if col.NeedBinary {
		return fmt.Sprintf("BINARY %s <=> BINARY %s", left, right)
	}
	return fmt.Sprintf("%s <=> %s", left, right)
}

// gateKeyRangeSQL 生成比对域的主键范围条件。
// startKey>0 时排除已删除部分；块区间用闭区间，相邻块不重叠。
func gateKeyRangeSQL(keyCol string, block BlockRange, startKey int64) string {
	k := qIdent(keyCol)
	parts := []string{fmt.Sprintf("%s BETWEEN %d AND %d", k, block.Lo, block.Hi)}
	if startKey > 0 {
		parts = append([]string{fmt.Sprintf("%s > %d", k, startKey)}, parts...)
	}
	return strings.Join(parts, " AND ")
}

// gateSourceScope 生成源表在比对域内的派生表。
// condition 放在派生表内部，避免拼到 JOIN 上产生列名歧义（源表与归档表列名相同）。
func gateSourceScope(src, condition, keyCol string, block BlockRange, startKey int64) string {
	var b strings.Builder
	b.WriteString("(SELECT * FROM ")
	b.WriteString(qIdent(src))
	b.WriteString(" WHERE ")
	if condition != "" {
		b.WriteString("(")
		b.WriteString(condition)
		b.WriteString(") AND ")
	}
	b.WriteString(gateKeyRangeSQL(keyCol, block, startKey))
	b.WriteString(")")
	return b.String()
}

// gateArchiveScope 生成归档表在比对域内的派生表。归档表没有条件列语义，只有主键范围。
func gateArchiveScope(arc, keyCol string, block BlockRange, startKey int64) string {
	return fmt.Sprintf("(SELECT * FROM %s WHERE %s)", qIdent(arc), gateKeyRangeSQL(keyCol, block, startKey))
}

// BuildGateSourceOnlyQuery 生成"源表独有行"查询：源表在域内有、归档表找不到对应主键。
// 命中返回 1 行即说明该块有差异，故 LIMIT 1。
func BuildGateSourceOnlyQuery(src, arc, condition, keyCol string, block BlockRange, startKey int64) string {
	return fmt.Sprintf("SELECT a.%s FROM %s a LEFT JOIN %s b ON a.%s = b.%s WHERE b.%s IS NULL LIMIT 1",
		qIdent(keyCol), gateSourceScope(src, condition, keyCol, block, startKey), qIdent(arc),
		qIdent(keyCol), qIdent(keyCol), qIdent(keyCol))
}

// BuildGateArchiveOnlyQuery 生成"归档独有行"查询：归档表在域内有、源表找不到对应主键
// （含源表该行已不再满足条件的情况）。
// 源表派生表必须和归档侧一样带块范围与续跑起点：JOIN 条件已保证两侧主键相等，
// 加上 BETWEEN 不改变结果集，却让优化器能走主键索引，避免每块都全表重建源表。
// condition 放在源表派生表内，保证 LEFT JOIN 的 IS NULL 判定不被条件列改动干扰。
func BuildGateArchiveOnlyQuery(src, arc, condition, keyCol string, block BlockRange, startKey int64) string {
	return fmt.Sprintf("SELECT b.%s FROM %s b LEFT JOIN %s a ON a.%s = b.%s WHERE a.%s IS NULL LIMIT 1",
		qIdent(keyCol), gateArchiveScope(arc, keyCol, block, startKey),
		gateSourceScope(src, condition, keyCol, block, startKey),
		qIdent(keyCol), qIdent(keyCol), qIdent(keyCol))
}

// BuildGateValueDiffQuery 生成"字段不一致"查询：两边主键都在，但有列值对不上。
// 全列用空值安全等于连接，任一列不等即命中；无列可比时返回空串（调用方据此跳过）。
func BuildGateValueDiffQuery(src, arc, condition, keyCol string, cols []GateColumn, block BlockRange, startKey int64) string {
	if len(cols) == 0 {
		return ""
	}
	exprs := make([]string, 0, len(cols))
	for _, c := range cols {
		exprs = append(exprs, gateCompareExpr(c, "a", "b"))
	}
	return fmt.Sprintf("SELECT a.%s FROM %s a JOIN %s b ON a.%s = b.%s WHERE NOT (%s) LIMIT 1",
		qIdent(keyCol), gateSourceScope(src, condition, keyCol, block, startKey), qIdent(arc),
		qIdent(keyCol), qIdent(keyCol), strings.Join(exprs, " AND "))
}

// GateBlockVerdict 是一个分块的判定结果。
type GateBlockVerdict struct {
	Block       BlockRange
	SourceOnly  bool // 源表独有行
	ArchiveOnly bool // 归档独有行
	ValueDiff   bool // 字段不一致
}

// HasDiff 判断该块是否有任一差异。
func (v GateBlockVerdict) HasDiff() bool {
	return v.SourceOnly || v.ArchiveOnly || v.ValueDiff
}

// GateOutcome 是一次精确闸门的全部产出。
type GateOutcome struct {
	DiffBlocks []GateBlockVerdict // 有差异的分块（无差异时为空）
	Blocks     int                // 实际比对的分块总数
	Rows       int64              // 比对域内源表行数（用于进度分母）
}

// gateQueryHasRow 执行一条 LIMIT 1 的探测查询，返回是否有行。
func gateQueryHasRow(ctx context.Context, db *sql.DB, query string) (bool, error) {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	if rows.Next() {
		return true, nil
	}
	return false, rows.Err()
}

// gateBlock 判定单个分块，返回该块的三类差异结果。
func gateBlock(ctx context.Context, db *sql.DB, t *TableCfg, keyCol string, cols []GateColumn, block BlockRange, startKey int64) (GateBlockVerdict, error) {
	v := GateBlockVerdict{Block: block}

	srcOnly, err := gateQueryHasRow(ctx, db, BuildGateSourceOnlyQuery(t.Name, t.ArchiveTable, t.Condition, keyCol, block, startKey))
	if err != nil {
		return v, fmt.Errorf("分块[%d,%d]检查源表独有行失败: %w", block.Lo, block.Hi, err)
	}
	v.SourceOnly = srcOnly

	arcOnly, err := gateQueryHasRow(ctx, db, BuildGateArchiveOnlyQuery(t.Name, t.ArchiveTable, t.Condition, keyCol, block, startKey))
	if err != nil {
		return v, fmt.Errorf("分块[%d,%d]检查归档独有行失败: %w", block.Lo, block.Hi, err)
	}
	v.ArchiveOnly = arcOnly

	diffSQL := BuildGateValueDiffQuery(t.Name, t.ArchiveTable, t.Condition, keyCol, cols, block, startKey)
	if diffSQL != "" {
		valDiff, err := gateQueryHasRow(ctx, db, diffSQL)
		if err != nil {
			return v, fmt.Errorf("分块[%d,%d]检查字段不一致失败: %w", block.Lo, block.Hi, err)
		}
		v.ValueDiff = valDiff
	}
	return v, nil
}

// BuildGateProgressLine 生成精确闸门的进度行。用块数作分母，与搬运进度条同风格。
func BuildGateProgressLine(done, total int, elapsed time.Duration) string {
	pct := ProgressPercent(int64(done), int64(total))
	return fmt.Sprintf("精确闸门进度: %s %3d%%  %s / %s 块  用时 %s",
		FormatProgressBar(pct, 24), pct,
		FormatCount(int64(done)), FormatCount(int64(total)), FormatDuration(elapsed))
}

// RunGate 执行第二档精确闸门：逐块比对，汇总差异块，带进度展示。
// purge 调用时同样走这里，保证删除前的闸门有可见进度。
func RunGate(ctx context.Context, db *sql.DB, t *TableCfg, startKey int64) (*GateOutcome, error) {
	pk, err := probePrimaryKey(ctx, db, t.Name)
	if err != nil {
		return nil, err
	}
	keyCol, err := judgePrimaryKeyUsable(t.KeyColumn, pk)
	if err != nil {
		return nil, err
	}
	colsMeta, err := tableColumns(ctx, db, t.Name)
	if err != nil {
		return nil, err
	}
	cols := buildGateColumns(colsMeta, keyCol)

	var lo, hi sql.NullInt64
	rangeSQL := fmt.Sprintf("SELECT MIN(%s), MAX(%s) FROM %s%s", qIdent(keyCol), qIdent(keyCol), qIdent(t.ArchiveTable), sampleWhere(BuildSampleWhereByKey(keyCol, startKey)))
	if err := db.QueryRowContext(ctx, rangeSQL).Scan(&lo, &hi); err != nil {
		return nil, fmt.Errorf("读取归档表主键范围失败: %w", err)
	}

	out := &GateOutcome{}
	if !lo.Valid || !hi.Valid {
		return out, nil
	}
	blockSize := FitBlockSize(lo.Int64, hi.Int64, t.Verify.BlockSize, t.Verify.BlockCountMax)
	blocks := MakeBlocks(lo.Int64, hi.Int64, blockSize)
	out.Blocks = len(blocks)
	out.Rows = hi.Int64 - lo.Int64 + 1

	started := time.Now()
	lastPercent := -1
	fmt.Print("\r" + BuildGateProgressLine(0, len(blocks), 0))
	for i, block := range blocks {
		v, err := gateBlock(ctx, db, t, keyCol, cols, block, startKey)
		if err != nil {
			return nil, err
		}
		if v.HasDiff() {
			out.DiffBlocks = append(out.DiffBlocks, v)
		}
		done := i + 1
		if pct := ProgressPercent(int64(done), int64(len(blocks))); pct != lastPercent || done == len(blocks) {
			fmt.Print("\r" + BuildGateProgressLine(done, len(blocks), time.Since(started)))
			lastPercent = pct
		}
	}
	fmt.Println()
	return out, nil
}

// gateStartKey 计算精确闸门的比对起点：复用删除进度逻辑，只比尚未删除的部分。
// 返回 (起点, 是否跳过)。删除已完成且指纹一致时无需再比。
func gateStartKey(ctx context.Context, db *sql.DB, cfg *Config, t *TableCfg, keyCol string) (int64, bool, error) {
	cp, err := LoadCheckpoint(cfg.Checkpoint.Dir, t.Name)
	if err != nil {
		return 0, false, err
	}
	fingerprint := ConfigFingerprint(*t)
	if ShouldSkipWhenPurged(cp, fingerprint) {
		fmt.Printf("表 %s 的删除已按当前配置完成，精确闸门无需再跑。\n", t.Name)
		return 0, true, nil
	}
	startKey := int64(0)
	if cp != nil && cp.Stage == "purging" {
		startKey = cp.PurgeLastKey
	}
	if cp != nil && cp.PurgePendingRows > 0 {
		rec, err := recoverPendingPurgeBatch(ctx, db, t, keyCol, cp)
		if err != nil {
			return 0, false, err
		}
		startKey = SampleStartKeyWithPending(cp, *rec, startKey)
	}
	return startKey, false, nil
}

// DoGate 执行第二档精确闸门动作：探测主键、算起点、逐块比对、出差异报告。
// startKey 由删除进度决定；校验失败时返回错误，调用方据此阻止删除。
func DoGate(ctx context.Context, db *sql.DB, cfg *Config, t *TableCfg) error {
	pk, err := probePrimaryKey(ctx, db, t.Name)
	if err != nil {
		return err
	}
	keyCol, err := judgePrimaryKeyUsable(t.KeyColumn, pk)
	if err != nil {
		return err
	}
	startKey, skip, err := gateStartKey(ctx, db, cfg, t, keyCol)
	if err != nil {
		return err
	}
	if skip {
		return nil
	}
	if startKey > 0 {
		fmt.Printf("表 %s 已有删除进度，精确闸门只对主键大于 %d 的部分比对。\n", t.Name, startKey)
	}
	out, err := RunGate(ctx, db, t, startKey)
	if err != nil {
		return err
	}
	report := FormatGateVerdicts(out)
	if len(out.DiffBlocks) > 0 {
		path, werr := OutputGateReport(cfg.Output.Dir, t.Name, report, time.Now())
		if werr != nil {
			return werr
		}
		return fmt.Errorf("精确闸门发现 %d 块差异，已停止；报告见 %s；源表未做任何改动", len(out.DiffBlocks), path)
	}
	fmt.Printf("表 %s 精确闸门通过：%d 块全部一致。\n", t.Name, out.Blocks)
	return nil
}

// OutputGateReport 写精确闸门差异报告文件。
func OutputGateReport(outputDir, table string, report string, at time.Time) (string, error) {
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return "", fmt.Errorf("创建输出目录失败: %w", err)
	}
	name := fmt.Sprintf("gate_%s_%s.txt", safeFileComponent(table), fileStamp(at))
	path := filepath.Join(outputDir, name)
	if err := os.WriteFile(path, []byte(report), reportFileMode); err != nil {
		return "", fmt.Errorf("写精确闸门报告失败: %w", err)
	}
	return path, nil
}

// FormatGateVerdicts 把差异块汇总成可打印的报告文字。
func FormatGateVerdicts(out *GateOutcome) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("精确闸门比对 %d 块，发现 %d 块差异：\n", out.Blocks, len(out.DiffBlocks)))
	for _, v := range out.DiffBlocks {
		var kinds []string
		if v.SourceOnly {
			kinds = append(kinds, "源表独有行")
		}
		if v.ArchiveOnly {
			kinds = append(kinds, "归档独有行")
		}
		if v.ValueDiff {
			kinds = append(kinds, "字段不一致")
		}
		sb.WriteString(fmt.Sprintf("  分块[%d,%d]：%s\n", v.Block.Lo, v.Block.Hi, strings.Join(kinds, "、")))
	}
	return sb.String()
}
