package main

import (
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

func TestBuildDeepProgressLine(t *testing.T) {
	line := BuildDeepProgressLine(3, 10, 65*time.Second)
	for _, want := range []string{"全量取证进度", "30%", "3 / 10", "01:05"} {
		if !strings.Contains(line, want) {
			t.Errorf("进度行应包含 %q，得到 %q", want, line)
		}
	}
}
