package main

import (
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
)

func kv(key int64, cols map[string]string) KeyedRow {
	row := KeyedRow{Key: key, Cols: make(map[string]NumericValue, len(cols))}
	for k, v := range cols {
		row.Cols[k] = TextValue(v)
	}
	return row
}

var deepTestCols = []string{"amount", "note"}
var deepTestKinds = map[string]NumericKind{"amount": NumericDecimal, "note": NumericNone}
var deepTestTols = Tolerances{}

func TestMergeCompareRowsIdentical(t *testing.T) {
	src := &sliceCursor{rows: []KeyedRow{kv(1, map[string]string{"amount": "10.00", "note": "a"}), kv(2, map[string]string{"amount": "20.00", "note": "b"})}}
	dst := &sliceCursor{rows: []KeyedRow{kv(1, map[string]string{"amount": "10.00", "note": "a"}), kv(2, map[string]string{"amount": "20.00", "note": "b"})}}
	diffs, err := MergeCompareRows(src, dst, deepTestCols, deepTestKinds, deepTestTols)
	if err != nil {
		t.Fatal(err)
	}
	if len(diffs) != 0 {
		t.Errorf("完全一致应无差异，得到 %+v", diffs)
	}
}

func TestMergeCompareRowsFieldDiff(t *testing.T) {
	src := &sliceCursor{rows: []KeyedRow{kv(1, map[string]string{"amount": "10.00", "note": "a"})}}
	dst := &sliceCursor{rows: []KeyedRow{kv(1, map[string]string{"amount": "11.00", "note": "a"})}}
	diffs, err := MergeCompareRows(src, dst, deepTestCols, deepTestKinds, deepTestTols)
	if err != nil {
		t.Fatal(err)
	}
	if len(diffs) != 1 || diffs[0].Kind != "字段不同" || diffs[0].Column != "amount" {
		t.Errorf("应抓到 amount 字段差异，得到 %+v", diffs)
	}
}

func TestMergeCompareRowsSrcExtra(t *testing.T) {
	src := &sliceCursor{rows: []KeyedRow{kv(1, map[string]string{"amount": "1", "note": "a"}), kv(3, map[string]string{"amount": "3", "note": "c"})}}
	dst := &sliceCursor{rows: []KeyedRow{kv(1, map[string]string{"amount": "1", "note": "a"}), kv(2, map[string]string{"amount": "2", "note": "b"})}}
	diffs, err := MergeCompareRows(src, dst, deepTestCols, deepTestKinds, deepTestTols)
	if err != nil {
		t.Fatal(err)
	}
	if len(diffs) != 2 {
		t.Fatalf("应抓到两侧各多一行，得到 %+v", diffs)
	}
	// 主键 2 只在归档表有（源表已被删），主键 3 只在源表有（搬运遗漏）。
	if diffs[0].Key != 2 || diffs[0].Kind != "归档独有" {
		t.Errorf("主键 2 应为归档独有，得到 %+v", diffs[0])
	}
	if diffs[1].Key != 3 || diffs[1].Kind != "源表独有" {
		t.Errorf("主键 3 应为源表独有，得到 %+v", diffs[1])
	}
}

func TestMergeCompareRowsTailDrain(t *testing.T) {
	src := &sliceCursor{rows: []KeyedRow{kv(1, map[string]string{"amount": "1", "note": "a"}), kv(2, map[string]string{"amount": "2", "note": "b"}), kv(3, map[string]string{"amount": "3", "note": "c"})}}
	dst := &sliceCursor{rows: []KeyedRow{kv(1, map[string]string{"amount": "1", "note": "a"})}}
	diffs, err := MergeCompareRows(src, dst, deepTestCols, deepTestKinds, deepTestTols)
	if err != nil {
		t.Fatal(err)
	}
	if len(diffs) != 2 || diffs[0].Key != 2 || diffs[1].Key != 3 {
		t.Errorf("源表尾部两行应全部报源表独有，得到 %+v", diffs)
	}
	for _, d := range diffs {
		if d.Kind != "源表独有" {
			t.Errorf("源表尾行应报源表独有，得到 %+v", d)
		}
	}
}

func TestMergeCompareRowsNullVsEmpty(t *testing.T) {
	src := &sliceCursor{rows: []KeyedRow{{Key: 1, Cols: map[string]NumericValue{"amount": NullValue(), "note": TextValue("a")}}}}
	dst := &sliceCursor{rows: []KeyedRow{{Key: 1, Cols: map[string]NumericValue{"amount": TextValue("0"), "note": TextValue("a")}}}}
	diffs, err := MergeCompareRows(src, dst, deepTestCols, deepTestKinds, deepTestTols)
	if err != nil {
		t.Fatal(err)
	}
	if len(diffs) != 1 || diffs[0].Column != "amount" {
		t.Errorf("NULL 与 0 应判为差异，得到 %+v", diffs)
	}
}

func TestMergeCompareRowsCappedTruncates(t *testing.T) {
	// 构造超过上限的差异：源表有 DeepDiffMax+5 行、归档表为空，全部报"源表独有"。
	rows := make([]KeyedRow, DeepDiffMax+5)
	for i := range rows {
		rows[i] = KeyedRow{Key: int64(i + 1), Cols: map[string]NumericValue{
			"amount": TextValue("1"), "note": TextValue("a"),
		}}
	}
	src := &sliceCursor{rows: rows}
	dst := &sliceCursor{}
	diffs, truncated, err := MergeCompareRowsCapped(src, dst, deepTestCols, deepTestKinds, deepTestTols, DeepDiffMax)
	if err != nil {
		t.Fatal(err)
	}
	if !truncated {
		t.Fatal("差异超过上限应标记截断")
	}
	if len(diffs) != DeepDiffMax {
		t.Fatalf("差异明细应截断到 %d 条，得到 %d", DeepDiffMax, len(diffs))
	}
}

func TestMergeCompareRowsCappedExactLimitNotTruncated(t *testing.T) {
	// 恰好等于上限且后面没有更多差异：不应误标"实际可能更多"。
	rows := make([]KeyedRow, DeepDiffMax)
	for i := range rows {
		rows[i] = KeyedRow{Key: int64(i + 1), Cols: map[string]NumericValue{
			"amount": TextValue("1"), "note": TextValue("a"),
		}}
	}
	diffs, truncated, err := MergeCompareRowsCapped(&sliceCursor{rows: rows}, &sliceCursor{}, deepTestCols, deepTestKinds, deepTestTols, DeepDiffMax)
	if err != nil {
		t.Fatal(err)
	}
	if truncated {
		t.Fatal("恰好等于上限且无更多差异时不应标记截断")
	}
	if len(diffs) != DeepDiffMax {
		t.Fatalf("应保留全部 %d 条，得到 %d", DeepDiffMax, len(diffs))
	}
}

func TestMergeCompareRowsCappedUnderLimit(t *testing.T) {
	newPair := func() (*sliceCursor, *sliceCursor) {
		return &sliceCursor{rows: []KeyedRow{kv(1, map[string]string{"amount": "1", "note": "a"})}}, &sliceCursor{}
	}
	src, dst := newPair()
	diffs, truncated, err := MergeCompareRowsCapped(src, dst, deepTestCols, deepTestKinds, deepTestTols, DeepDiffMax)
	if err != nil {
		t.Fatal(err)
	}
	if truncated || len(diffs) != 1 {
		t.Fatalf("未超上限不应截断，得到 %d 条、truncated=%v", len(diffs), truncated)
	}
	// 原签名的包装函数行为必须不变，现有调用方无需改动。
	src, dst = newPair()
	got, err := MergeCompareRows(src, dst, deepTestCols, deepTestKinds, deepTestTols)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("原签名包装函数行为应不变，得到 %d 条", len(got))
	}
}

// TestAppendCappedDiffsCoversBoundaries 覆盖 RunDeep 汇总层的全局上限边界：
// 两块各 5000 恰好上限不应误标、超上限必须截断、块内截断标记要向上传递、
// 明细已满后还有新差异必须标注（此前这个分支会漏标）。
func TestAppendCappedDiffsCoversBoundaries(t *testing.T) {
	makeDiffs := func(n int64) []DeepDiff {
		diffs := make([]DeepDiff, n)
		for i := range diffs {
			diffs[i] = DeepDiff{Key: int64(i + 1), Kind: "源表独有"}
		}
		return diffs
	}
	t.Run("两块累计恰好上限不误标", func(t *testing.T) {
		out := &DeepOutcome{}
		appendCappedDiffs(out, makeDiffs(DeepDiffMax/2), false)
		appendCappedDiffs(out, makeDiffs(DeepDiffMax/2), false)
		if len(out.Diffs) != DeepDiffMax || out.Truncated {
			t.Fatalf("恰好 %d 条且无更多不应标记截断，实际 %d 条 truncated=%v", DeepDiffMax, len(out.Diffs), out.Truncated)
		}
	})
	t.Run("超上限截断", func(t *testing.T) {
		out := &DeepOutcome{}
		appendCappedDiffs(out, makeDiffs(DeepDiffMax-1), false)
		appendCappedDiffs(out, makeDiffs(5), false)
		if len(out.Diffs) != DeepDiffMax || !out.Truncated {
			t.Fatalf("超出上限应截断并标记，实际 %d 条 truncated=%v", len(out.Diffs), out.Truncated)
		}
	})
	t.Run("块内截断标记传递", func(t *testing.T) {
		out := &DeepOutcome{}
		appendCappedDiffs(out, makeDiffs(1), true)
		if len(out.Diffs) != 1 || !out.Truncated {
			t.Fatalf("块内截断应向上传播，实际 %d 条 truncated=%v", len(out.Diffs), out.Truncated)
		}
	})
	t.Run("明细已满后还有差异必须标注", func(t *testing.T) {
		out := &DeepOutcome{}
		appendCappedDiffs(out, makeDiffs(DeepDiffMax), false)
		appendCappedDiffs(out, makeDiffs(1), false)
		if len(out.Diffs) != DeepDiffMax || !out.Truncated {
			t.Fatalf("满额后丢弃新差异必须标注，实际 %d 条 truncated=%v", len(out.Diffs), out.Truncated)
		}
	})
}

func TestFormatDeepReportMarksTruncation(t *testing.T) {
	out := &DeepOutcome{Blocks: 3, Diffs: []DeepDiff{{Key: 1, Kind: "源表独有"}}, Truncated: true}
	report := FormatDeepReport("orders", "orders_arc", out)
	if !strings.Contains(report, "已达上限") || !strings.Contains(report, "截断") {
		t.Fatalf("报告应标注截断，得到 %s", report)
	}
}

func TestBuildDeepProgressLine(t *testing.T) {
	line := BuildDeepProgressLine(3, 10, 65*time.Second)
	for _, want := range []string{"全量取证进度", "30%", "3 / 10", "01:05"} {
		if !strings.Contains(line, want) {
			t.Errorf("进度行应包含 %q，得到 %q", want, line)
		}
	}
}

func TestReportFilesArePrivate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 文件系统不保存 Unix 权限位，跳过文件模式断言")
	}
	dir := t.TempDir()
	now := time.Now()
	var paths []string
	if p, err := OutputDeepReport(dir, "orders", "deep report", now); err != nil {
		t.Fatal(err)
	} else {
		paths = append(paths, p)
	}
	if p, err := OutputGateReport(dir, "orders", "gate report", now); err != nil {
		t.Fatal(err)
	} else {
		paths = append(paths, p)
	}
	if p, err := writePreflightReport(dir, &PreflightResult{Table: "orders"}, nil, "", now); err != nil {
		t.Fatal(err)
	} else {
		paths = append(paths, p)
	}
	if p, err := outputSQL(dir, "review_orders.sql", "-- sql"); err != nil {
		t.Fatal(err)
	} else {
		paths = append(paths, p)
	}
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0600 {
			t.Errorf("报告文件权限应为 0600（仅文件所有者可读写），实际 %o: %s", got, p)
		}
	}
}
