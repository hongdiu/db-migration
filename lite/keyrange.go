// 校验范围：gate、deep、verify 共用同一套"本次校验要检查哪些主键"的判定。
//
// 只按归档表 MIN/MAX 划范围会漏掉源表独有的数据：源表主键 1、100，归档表只有主键 1 时，
// 范围取 [1,1]，主键 100 永远不会被检查，工具却可能给出"全部一致"的结论；
// 归档表为空时更会直接返回零分块，哪怕源表还有一整表数据。
//
// 因此两侧分别算有效范围，再取并集边界：
//
//	源表有效范围：满足迁移条件，且主键大于删除起点
//	归档表有效范围：主键大于删除起点
//	最终分块下界：两侧有效下界中的较小值
//	最终分块上界：两侧有效上界中的较大值
//
// 迁移条件只作用于源表：把它套到归档表上，会把"已不再满足条件"的行排除掉，
// 归档独有行就被漏报了。删除起点只排除已经删除的前段数据，不用来跳过尚未校验的数据。
package main

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strings"
)

// KeyRange 是单侧表在本次校验中的有效主键范围。Valid 为 false 表示该侧没有有效数据。
type KeyRange struct {
	Valid bool
	Lo    int64
	Hi    int64
}

// MergeKeyRanges 合并两侧有效范围，取并集边界。
// 两侧都没有有效数据时返回零值，调用方据此走零分块（两侧都空时正常通过）。
// 只有一侧有数据时返回那一侧的范围，另一侧的全部主键都会落在比对域内。
func MergeKeyRanges(src, dst KeyRange) KeyRange {
	switch {
	case !src.Valid:
		return dst
	case !dst.Valid:
		return src
	}
	out := KeyRange{Valid: true, Lo: src.Lo, Hi: src.Hi}
	if dst.Lo < out.Lo {
		out.Lo = dst.Lo
	}
	if dst.Hi > out.Hi {
		out.Hi = dst.Hi
	}
	return out
}

// KeySpan 返回范围内的键值个数（含两端），溢出时封顶到 math.MaxInt64。
// 并集范围可能横跨整个 int64 区间，直接做 hi-lo+1 会溢出成负数，
// 而这个值只用来当进度分母，封顶即可，不影响比对结论。
func KeySpan(r KeyRange) int64 {
	if !r.Valid {
		return 0
	}
	span := uint64(r.Hi) - uint64(r.Lo) // 键值个数 - 1
	if span == ^uint64(0) {
		return math.MaxInt64
	}
	n := span + 1
	if n > uint64(math.MaxInt64) {
		return math.MaxInt64
	}
	return int64(n)
}

// BuildKeyRangeQuery 生成"读取单侧有效主键范围"的 SQL。
// condition 只用于源表（迁移条件），归档表调用时必须传空串。
// startKey 大于 0 时两侧都排除已删除的前段，与 gateKeyRangeSQL 的续跑口径一致。
func BuildKeyRangeQuery(table, keyCol, condition string, startKey int64) string {
	q := fmt.Sprintf("SELECT MIN(%s), MAX(%s) FROM %s", qIdent(keyCol), qIdent(keyCol), qIdent(table))
	var parts []string
	if condition != "" {
		parts = append(parts, "("+condition+")")
	}
	if startKey > 0 {
		parts = append(parts, fmt.Sprintf("%s > %d", qIdent(keyCol), startKey))
	}
	if len(parts) > 0 {
		q += " WHERE " + strings.Join(parts, " AND ")
	}
	return q
}

// QueryKeyRange 读取单侧有效主键范围；该侧无有效数据时返回 Valid=false。
func QueryKeyRange(ctx context.Context, db *sql.DB, table, keyCol, condition string, startKey int64) (KeyRange, error) {
	var lo, hi sql.NullInt64
	if err := db.QueryRowContext(ctx, BuildKeyRangeQuery(table, keyCol, condition, startKey)).Scan(&lo, &hi); err != nil {
		return KeyRange{}, fmt.Errorf("读取表 %s 主键范围失败: %w", table, err)
	}
	if !lo.Valid || !hi.Valid {
		return KeyRange{}, nil
	}
	return KeyRange{Valid: true, Lo: lo.Int64, Hi: hi.Int64}, nil
}

// EffectiveKeyRange 计算本次校验的最终分块范围：源表与归档表有效范围的并集。
// gate、deep 的逐块比对与 verify 的主键分块计数都走这里，
// 保证三个命令对"检查哪些主键"的理解一致。
func EffectiveKeyRange(ctx context.Context, db *sql.DB, t *TableCfg, keyCol string, startKey int64) (KeyRange, error) {
	srcRange, err := QueryKeyRange(ctx, db, t.Name, keyCol, t.Condition, startKey)
	if err != nil {
		return KeyRange{}, err
	}
	dstRange, err := QueryKeyRange(ctx, db, t.ArchiveTable, keyCol, "", startKey)
	if err != nil {
		return KeyRange{}, err
	}
	return MergeKeyRanges(srcRange, dstRange), nil
}
