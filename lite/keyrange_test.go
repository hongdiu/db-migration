package main

import (
	"math"
	"strings"
	"testing"
)

// TestMergeKeyRangesCoversBothSides 覆盖方案 4.1.3 的边界规则：
// 范围必须由两侧共同确定，源表独有数据落在归档范围之外时也必须被覆盖。
func TestMergeKeyRangesCoversBothSides(t *testing.T) {
	cases := []struct {
		name string
		src  KeyRange
		dst  KeyRange
		want KeyRange
		note string
	}{
		{
			name: "源表范围超出归档表上界",
			src:  KeyRange{Valid: true, Lo: 1, Hi: 100},
			dst:  KeyRange{Valid: true, Lo: 1, Hi: 1},
			want: KeyRange{Valid: true, Lo: 1, Hi: 100},
			note: "主键 100 是源表独有，必须落在比对域内",
		},
		{
			name: "源表范围低于归档表下界",
			src:  KeyRange{Valid: true, Lo: 50, Hi: 50},
			dst:  KeyRange{Valid: true, Lo: 1, Hi: 100},
			want: KeyRange{Valid: true, Lo: 1, Hi: 100},
			note: "主键 1、100 是归档独有，必须落在比对域内",
		},
		{
			name: "归档表范围包围源表",
			src:  KeyRange{Valid: true, Lo: 50, Hi: 100},
			dst:  KeyRange{Valid: true, Lo: 1, Hi: 200},
			want: KeyRange{Valid: true, Lo: 1, Hi: 200},
			note: "两侧独有行都要被检查",
		},
		{
			name: "源表范围包围归档表",
			src:  KeyRange{Valid: true, Lo: 1, Hi: 200},
			dst:  KeyRange{Valid: true, Lo: 50, Hi: 100},
			want: KeyRange{Valid: true, Lo: 1, Hi: 200},
			note: "与上一条对称",
		},
		{
			name: "归档表为空",
			src:  KeyRange{Valid: true, Lo: 1, Hi: 100},
			dst:  KeyRange{},
			want: KeyRange{Valid: true, Lo: 1, Hi: 100},
			note: "不能零分块直接通过，源表全部行都要报告为源表独有",
		},
		{
			name: "源表为空",
			src:  KeyRange{},
			dst:  KeyRange{Valid: true, Lo: 1, Hi: 100},
			want: KeyRange{Valid: true, Lo: 1, Hi: 100},
			note: "归档全部行都要报告为归档独有",
		},
		{
			name: "两侧都为空",
			src:  KeyRange{},
			dst:  KeyRange{},
			want: KeyRange{},
			note: "零分块，正常通过",
		},
		{
			name: "两侧范围相同",
			src:  KeyRange{Valid: true, Lo: 1, Hi: 100},
			dst:  KeyRange{Valid: true, Lo: 1, Hi: 100},
			want: KeyRange{Valid: true, Lo: 1, Hi: 100},
			note: "无删除进度时的常规情况",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := MergeKeyRanges(tc.src, tc.dst)
			if got != tc.want {
				t.Fatalf("合并结果 %+v，期望 %+v（%s）", got, tc.want, tc.note)
			}
		})
	}
}

// TestMergedRangeBlocksCoverExtremeKey 验证单侧孤点（远超另一侧最大值）仍被并集覆盖，
// 且分块数受 block_count_max 约束，不会因跨度巨大切成天文数字块。
func TestMergedRangeBlocksCoverExtremeKey(t *testing.T) {
	src := KeyRange{Valid: true, Lo: 1, Hi: 1_000_000_000_000}
	dst := KeyRange{Valid: true, Lo: 1, Hi: 10}
	merged := MergeKeyRanges(src, dst)
	if merged.Hi != 1_000_000_000_000 {
		t.Fatalf("并集上界应覆盖源表孤点，得到 %d", merged.Hi)
	}

	const blockSize = 100000
	const maxBlocks = 50
	fitted := FitBlockSize(merged.Lo, merged.Hi, blockSize, maxBlocks)
	blocks := MakeBlocks(merged.Lo, merged.Hi, fitted)
	if len(blocks) == 0 {
		t.Fatal("并集范围应切出分块")
	}
	if len(blocks) > maxBlocks {
		t.Fatalf("分块数 %d 超过上限 %d", len(blocks), maxBlocks)
	}
	if blocks[0].Lo != merged.Lo || blocks[len(blocks)-1].Hi != merged.Hi {
		t.Fatalf("分块必须完整覆盖 [%d,%d]，实际首块 %+v 末块 %+v",
			merged.Lo, merged.Hi, blocks[0], blocks[len(blocks)-1])
	}
}

// TestMergedRangeBlocksLeaveNoGap 验证分块左闭右闭、相邻不重叠不留空隙，
// 主键空洞只会形成空分块，不能因此跳过真实数据所在区间。
func TestMergedRangeBlocksLeaveNoGap(t *testing.T) {
	merged := MergeKeyRanges(
		KeyRange{Valid: true, Lo: 1, Hi: 1000},
		KeyRange{Valid: true, Lo: 500, Hi: 3000},
	)
	blocks := MakeBlocks(merged.Lo, merged.Hi, 400)
	if len(blocks) == 0 {
		t.Fatal("应切出分块")
	}
	wantLo := merged.Lo
	for i, b := range blocks {
		if b.Lo != wantLo {
			t.Fatalf("第 %d 块下界 %d 应等于上一块上界+1（%d），分块间不得留空隙", i, b.Lo, wantLo)
		}
		if b.Hi < b.Lo {
			t.Fatalf("第 %d 块区间非法：%+v", i, b)
		}
		wantLo = b.Hi + 1
	}
	if blocks[len(blocks)-1].Hi != merged.Hi {
		t.Fatalf("末块上界应等于并集上界 %d，得到 %d", merged.Hi, blocks[len(blocks)-1].Hi)
	}
}

// TestBuildKeyRangeQueryScope 验证迁移条件只作用于源表、删除起点两侧都生效。
func TestBuildKeyRangeQueryScope(t *testing.T) {
	src := BuildKeyRangeQuery("orders", "id", "created_at < '2024-01-01'", 500)
	if !strings.Contains(src, "FROM `orders`") {
		t.Errorf("源表范围查询应查源表，得到 %s", src)
	}
	if !strings.Contains(src, "(created_at < '2024-01-01')") {
		t.Errorf("源表范围查询应带迁移条件，得到 %s", src)
	}
	if !strings.Contains(src, "`id` > 500") {
		t.Errorf("源表范围查询应排除已删除前段，得到 %s", src)
	}

	// 归档表不能带迁移条件：否则"已不再满足条件"的行被排除，归档独有行就漏报了。
	arc := BuildKeyRangeQuery("orders_archive", "id", "", 500)
	if !strings.Contains(arc, "FROM `orders_archive`") {
		t.Errorf("归档表范围查询应查归档表，得到 %s", arc)
	}
	if strings.Contains(arc, "created_at") {
		t.Errorf("归档表范围查询不得带迁移条件，得到 %s", arc)
	}
	if !strings.Contains(arc, "`id` > 500") {
		t.Errorf("归档表范围查询应排除已删除前段，得到 %s", arc)
	}

	// 无删除进度时两侧都不加主键下限，避免漏掉主键为 0 或负数的行。
	noStart := BuildKeyRangeQuery("orders", "id", "", 0)
	if strings.Contains(noStart, "> 0") {
		t.Errorf("无删除进度时不应加主键下限，得到 %s", noStart)
	}
	if strings.Contains(noStart, "WHERE") {
		t.Errorf("无条件无起点时不应生成 WHERE，得到 %s", noStart)
	}
}

// TestKeySpanNoOverflow 验证并集范围横跨整个 int64 区间时跨度不会溢出成负数。
func TestKeySpanNoOverflow(t *testing.T) {
	cases := []struct {
		name string
		r    KeyRange
		want int64
	}{
		{"无有效数据", KeyRange{}, 0},
		{"单键", KeyRange{Valid: true, Lo: 7, Hi: 7}, 1},
		{"常规区间", KeyRange{Valid: true, Lo: 1, Hi: 100}, 100},
		{"负下界", KeyRange{Valid: true, Lo: -10, Hi: 10}, 21},
		{"横跨全区间封顶", KeyRange{Valid: true, Lo: math.MinInt64, Hi: math.MaxInt64}, math.MaxInt64},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := KeySpan(tc.r); got != tc.want {
				t.Fatalf("KeySpan=%d，期望 %d", got, tc.want)
			}
		})
	}
}
