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

// exactTestKinds 是全量取证精确比较测试用的列类型：score 为 DOUBLE，note 为文本。
var exactTestCols = []string{"score", "note"}
var exactTestKinds = map[string]NumericKind{"score": NumericDouble, "note": NumericNone}

// looseTols 是被故意调大的配置容差：用来确认 deep 不受配置影响，sample 才受影响。
var looseTols = Tolerances{
	Float:  Tolerance{Abs: 1.0, Rel: 0.1},
	Double: Tolerance{Abs: 1.0, Rel: 0.1},
}

func exactPair(srcScore, dstScore, srcNote, dstNote string) (*sliceCursor, *sliceCursor) {
	src := &sliceCursor{rows: []KeyedRow{{Key: 1, Cols: map[string]NumericValue{
		"score": TextValue(srcScore), "note": TextValue(srcNote),
	}}}}
	dst := &sliceCursor{rows: []KeyedRow{{Key: 1, Cols: map[string]NumericValue{
		"score": TextValue(dstScore), "note": TextValue(dstNote),
	}}}}
	return src, dst
}

// TestDeepExactIgnoresConfiguredTolerance 覆盖方案 7.3 的核心口径：
// 同一处浮点差异，抽样按配置容差放过，全量取证必须报出来。
func TestDeepExactIgnoresConfiguredTolerance(t *testing.T) {
	// 1.0 与 1.05：差值 0.05，远在放大的配置容差内。
	src, dst := exactPair("1.0", "1.05", "a", "a")

	sampleDiffs, err := MergeCompareRows(src, dst, exactTestCols, exactTestKinds, looseTols)
	if err != nil {
		t.Fatal(err)
	}
	if len(sampleDiffs) != 0 {
		t.Fatalf("抽样口径应按配置容差放过，得到 %+v", sampleDiffs)
	}

	src, dst = exactPair("1.0", "1.05", "a", "a")
	deepDiffs, truncated, err := MergeCompareRowsExact(src, dst, exactTestCols, exactTestKinds)
	if err != nil {
		t.Fatal(err)
	}
	if truncated {
		t.Fatal("单行差异不应触发截断")
	}
	if len(deepDiffs) != 1 || deepDiffs[0].Column != "score" {
		t.Fatalf("全量取证应按零容差报出浮点差异，得到 %+v", deepDiffs)
	}
}

// TestDeepExactFloatBoundaries 覆盖浮点精确比较的边界：
// 写法不同但数值相同判等、真实差异判不等、负零与零判等。
func TestDeepExactFloatBoundaries(t *testing.T) {
	cases := []struct {
		name     string
		src      string
		dst      string
		wantDiff bool
	}{
		{"数值写法不同判等", "1.0", "1.00", false},
		{"真实差异判不等", "1.0", "1.1", true},
		{"负零与零判等", "-0", "0", false},
		{"完全相同判等", "3.14159", "3.14159", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src, dst := exactPair(tc.src, tc.dst, "a", "a")
			diffs, _, err := MergeCompareRowsExact(src, dst, exactTestCols, exactTestKinds)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantDiff && len(diffs) != 1 {
				t.Fatalf("应报出差异，得到 %+v", diffs)
			}
			if !tc.wantDiff && len(diffs) != 0 {
				t.Fatalf("不应报差异，得到 %+v", diffs)
			}
		})
	}
}

// TestDeepExactNullAndTextBoundaries 覆盖 NULL 与 0、空字符串严格区分，文本大小写敏感。
func TestDeepExactNullAndTextBoundaries(t *testing.T) {
	// NULL 与 0。
	src := &sliceCursor{rows: []KeyedRow{{Key: 1, Cols: map[string]NumericValue{
		"score": NullValue(), "note": TextValue("a"),
	}}}}
	dst := &sliceCursor{rows: []KeyedRow{{Key: 1, Cols: map[string]NumericValue{
		"score": TextValue("0"), "note": TextValue("a"),
	}}}}
	diffs, _, err := MergeCompareRowsExact(src, dst, exactTestCols, exactTestKinds)
	if err != nil {
		t.Fatal(err)
	}
	if len(diffs) != 1 || diffs[0].Column != "score" {
		t.Fatalf("NULL 与 0 应判为差异，得到 %+v", diffs)
	}

	// NULL 与空字符串。
	src = &sliceCursor{rows: []KeyedRow{{Key: 1, Cols: map[string]NumericValue{
		"score": TextValue("1"), "note": NullValue(),
	}}}}
	dst = &sliceCursor{rows: []KeyedRow{{Key: 1, Cols: map[string]NumericValue{
		"score": TextValue("1"), "note": TextValue(""),
	}}}}
	diffs, _, err = MergeCompareRowsExact(src, dst, exactTestCols, exactTestKinds)
	if err != nil {
		t.Fatal(err)
	}
	if len(diffs) != 1 || diffs[0].Column != "note" {
		t.Fatalf("NULL 与空字符串应判为差异，得到 %+v", diffs)
	}

	// 两侧都是 NULL：相等。
	src = &sliceCursor{rows: []KeyedRow{{Key: 1, Cols: map[string]NumericValue{
		"score": NullValue(), "note": NullValue(),
	}}}}
	dst = &sliceCursor{rows: []KeyedRow{{Key: 1, Cols: map[string]NumericValue{
		"score": NullValue(), "note": NullValue(),
	}}}}
	diffs, _, err = MergeCompareRowsExact(src, dst, exactTestCols, exactTestKinds)
	if err != nil {
		t.Fatal(err)
	}
	if len(diffs) != 0 {
		t.Fatalf("两侧均为 NULL 应判等，得到 %+v", diffs)
	}

	// 文本大小写不同：按字符串精确比较，必须报差异。
	src, dst = exactPair("1", "1", "A", "a")
	diffs, _, err = MergeCompareRowsExact(src, dst, exactTestCols, exactTestKinds)
	if err != nil {
		t.Fatal(err)
	}
	if len(diffs) != 1 || diffs[0].Column != "note" {
		t.Fatalf("文本大小写不同应判为差异，得到 %+v", diffs)
	}
}

// TestDeepExactReportsNaNAndInf 确认 NaN/Inf 明确报差异并说明原因，不静默放过。
func TestDeepExactReportsNaNAndInf(t *testing.T) {
	cases := []struct {
		name     string
		src      string
		dst      string
		wantWord string
	}{
		{"一侧 NaN", "NaN", "1.0", "NaN"},
		{"两侧都是 NaN", "NaN", "NaN", "NaN"},
		{"一侧 Inf", "Inf", "1.0", "Inf"},
		{"两侧都是 Inf", "Inf", "Inf", "Inf"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src, dst := exactPair(tc.src, tc.dst, "a", "a")
			diffs, _, err := MergeCompareRowsExact(src, dst, exactTestCols, exactTestKinds)
			if err != nil {
				t.Fatal(err)
			}
			if len(diffs) != 1 {
				t.Fatalf("%s 应报出差异，得到 %+v", tc.name, diffs)
			}
			if !strings.Contains(diffs[0].Reason, tc.wantWord) {
				t.Fatalf("差异说明应点明 %s，得到 %q", tc.wantWord, diffs[0].Reason)
			}
		})
	}
}

// TestCompareExactRowMatchesSampleExceptTolerance 确认精确行比较入口与抽样口径只在浮点阈值上不同：
// 整数、定点小数与非数值列的判定完全一致。
func TestCompareExactRowMatchesSampleExceptTolerance(t *testing.T) {
	cols := []string{"amount", "note"}
	kinds := map[string]NumericKind{"amount": NumericDecimal, "note": NumericNone}
	srcRow := map[string]NumericValue{"amount": TextValue("10.00"), "note": TextValue("a")}
	dstRow := map[string]NumericValue{"amount": TextValue("10.0"), "note": TextValue("a")}

	if diffs := CompareExactRow(1, cols, kinds, srcRow, dstRow); len(diffs) != 0 {
		t.Fatalf("定点小数写法不同应判等，得到 %+v", diffs)
	}
	if diffs := CompareSampledRow(1, cols, kinds, srcRow, dstRow, looseTols); len(diffs) != 0 {
		t.Fatalf("抽样口径同样应判等，得到 %+v", diffs)
	}

	dstRow["amount"] = TextValue("10.01")
	if diffs := CompareExactRow(1, cols, kinds, srcRow, dstRow); len(diffs) != 1 {
		t.Fatalf("定点小数真实差异应报出，得到 %+v", diffs)
	}
}
