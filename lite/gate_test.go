package main

import (
	"strings"
	"testing"
	"time"
)

func TestBuildGateColumnsSkipsGeneratedAndKey(t *testing.T) {
	cols := []ColumnMeta{
		{Name: "id", DataType: "bigint"},
		{Name: "amount", DataType: "decimal"},
		{Name: "note", DataType: "varchar"},
		{Name: "calc", DataType: "int", Extra: "VIRTUAL GENERATED"},
		{Name: "stored_calc", DataType: "int", Extra: "STORED GENERATED"},
	}
	got := buildGateColumns(cols, "id")
	if len(got) != 2 {
		t.Fatalf("应保留 amount、note 两列，得到 %d 列: %+v", len(got), got)
	}
	if got[0].Name != "amount" || got[0].NeedBinary {
		t.Errorf("amount 应为数值列、不用 BINARY: %+v", got[0])
	}
	if got[1].Name != "note" || !got[1].NeedBinary {
		t.Errorf("note 应为文本列、需要 BINARY: %+v", got[1])
	}
}

func TestGateCompareExprNullSafeAndBinary(t *testing.T) {
	num := gateCompareExpr(GateColumn{Name: "amount", NeedBinary: false}, "a", "b")
	if num != "a.`amount` <=> b.`amount`" {
		t.Errorf("数值列应用空值安全等于，得到 %q", num)
	}
	text := gateCompareExpr(GateColumn{Name: "note", NeedBinary: true}, "a", "b")
	if !strings.Contains(text, "BINARY a.`note` <=> BINARY b.`note`") {
		t.Errorf("文本列应逐字节比较，得到 %q", text)
	}
}

func TestGateKeyRangeRespectsStartKey(t *testing.T) {
	block := BlockRange{Lo: 100, Hi: 200}
	withStart := gateKeyRangeSQL("id", block, 50)
	if !strings.Contains(withStart, "`id` > 50") || !strings.Contains(withStart, "`id` BETWEEN 100 AND 200") {
		t.Errorf("续跑时应同时限制起点与块区间，得到 %q", withStart)
	}
	noStart := gateKeyRangeSQL("id", block, 0)
	if strings.Contains(noStart, "> 0") {
		t.Errorf("无续跑起点时不应加主键下限，得到 %q", noStart)
	}
}

func TestBuildGateQueriesStructure(t *testing.T) {
	block := BlockRange{Lo: 1, Hi: 1000}
	cond := "created_at < '2024-01-01'"

	srcOnly := BuildGateSourceOnlyQuery("orders", "orders_arc", cond, "id", block, 0)
	if !strings.Contains(srcOnly, "LEFT JOIN `orders_arc`") || !strings.Contains(srcOnly, "IS NULL") {
		t.Errorf("源表独有查询应为 LEFT JOIN + IS NULL: %s", srcOnly)
	}
	if !strings.Contains(srcOnly, "("+cond+")") || !strings.Contains(srcOnly, "LIMIT 1") {
		t.Errorf("源表独有查询应带条件与 LIMIT 1: %s", srcOnly)
	}

	arcOnly := BuildGateArchiveOnlyQuery("orders", "orders_arc", cond, "id", block, 0)
	if !strings.Contains(arcOnly, "`orders_arc` WHERE") || !strings.Contains(arcOnly, "LEFT JOIN (SELECT * FROM `orders` WHERE") {
		t.Errorf("归档独有查询应限制归档域、对源表派生表带条件: %s", arcOnly)
	}

	cols := []GateColumn{{Name: "amount"}, {Name: "note", NeedBinary: true}}
	diff := BuildGateValueDiffQuery("orders", "orders_arc", cond, "id", cols, block, 0)
	if !strings.Contains(diff, "JOIN `orders_arc`") || !strings.Contains(diff, "NOT (") {
		t.Errorf("字段不一致查询应为 JOIN + NOT(...): %s", diff)
	}
	if !strings.Contains(diff, "a.`amount` <=> b.`amount`") || !strings.Contains(diff, "BINARY a.`note` <=> BINARY b.`note`") {
		t.Errorf("字段不一致查询应全列空值安全比较: %s", diff)
	}
}

func TestBuildGateArchiveOnlyQueryHasKeyRange(t *testing.T) {
	block := BlockRange{Lo: 100, Hi: 200}
	// 无条件时源表派生表也必须带块主键范围：否则优化器可能对每块全表重建源表。
	got := BuildGateArchiveOnlyQuery("orders", "orders_arc", "", "id", block, 0)
	if !strings.Contains(got, "(SELECT * FROM `orders` WHERE `id` BETWEEN 100 AND 200)") {
		t.Errorf("无条件时源表派生表应带块主键范围，得到 %s", got)
	}
	// 有条件时，条件与主键范围都要留在源表派生表内。
	got = BuildGateArchiveOnlyQuery("orders", "orders_arc", "created_at < '2024-01-01'", "id", block, 50)
	if !strings.Contains(got, "(created_at < '2024-01-01') AND `id` > 50 AND `id` BETWEEN 100 AND 200") {
		t.Errorf("有条件时源表派生表应同时带条件与主键范围，得到 %s", got)
	}
}

func TestBuildGateValueDiffQueryNoColumns(t *testing.T) {
	got := BuildGateValueDiffQuery("s", "a", "", "id", nil, BlockRange{Lo: 1, Hi: 10}, 0)
	if got != "" {
		t.Errorf("无可比对列时应返回空串，调用方据此跳过，得到 %q", got)
	}
}

func TestGateBlockVerdictHasDiff(t *testing.T) {
	cases := []struct {
		v    GateBlockVerdict
		want bool
	}{
		{GateBlockVerdict{}, false},
		{GateBlockVerdict{SourceOnly: true}, true},
		{GateBlockVerdict{ArchiveOnly: true}, true},
		{GateBlockVerdict{ValueDiff: true}, true},
	}
	for i, c := range cases {
		if got := c.v.HasDiff(); got != c.want {
			t.Errorf("case %d: HasDiff=%v, want %v", i, got, c.want)
		}
	}
}

func TestBuildGateProgressLine(t *testing.T) {
	line := BuildGateProgressLine(2, 10, 32*time.Second)
	for _, want := range []string{"精确闸门进度", "20%", "2 / 10", "00:32"} {
		if !strings.Contains(line, want) {
			t.Errorf("进度行应包含 %q，得到 %q", want, line)
		}
	}
}

func TestFormatGateVerdicts(t *testing.T) {
	out := &GateOutcome{
		Blocks: 5,
		DiffBlocks: []GateBlockVerdict{
			{Block: BlockRange{Lo: 1, Hi: 100}, SourceOnly: true, ValueDiff: true},
		},
	}
	report := FormatGateVerdicts(out)
	for _, want := range []string{"比对 5 块", "发现 1 块差异", "源表独有行", "字段不一致"} {
		if !strings.Contains(report, want) {
			t.Errorf("报告应包含 %q，得到 %q", want, report)
		}
	}
}
