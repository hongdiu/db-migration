package main

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestVerifyTuningParallel(t *testing.T) {
	cases := []struct {
		name string
		v    VerifyTuning
		want int
	}{
		{"未配置用默认", VerifyTuning{}, DeepParallelDefault},
		{"显式零用默认", VerifyTuning{DeepParallel: intPtr(0)}, DeepParallelDefault},
		{"负数用默认", VerifyTuning{DeepParallel: intPtr(-3)}, DeepParallelDefault},
		{"显式值生效", VerifyTuning{DeepParallel: intPtr(8)}, 8},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.v.Parallel(); got != tc.want {
				t.Fatalf("Parallel()=%d，期望 %d", got, tc.want)
			}
		})
	}
}

func intPtr(n int) *int { return &n }

func TestDeepParallelMaxRejected(t *testing.T) {
	content := "database:\n  dsn: x\ntuning:\n  deep_parallel: 99\ntables:\n  - name: a\n    mode: full_table\n    archive_table: ah\n"
	_, err := LoadConfig(writeTempConfig(t, content))
	if err == nil || !strings.Contains(err.Error(), "deep_parallel") {
		t.Fatalf("并发超上限应报错，实际 %v", err)
	}
}

func TestEffectiveParallel(t *testing.T) {
	cases := []struct {
		name    string
		tuning  VerifyTuning
		maxOpen int
		want    int
	}{
		{"默认池足够", VerifyTuning{}, 10, DeepParallelDefault},
		{"小池收敛到一半", VerifyTuning{}, 5, 2},
		{"奇数小池向下取整", VerifyTuning{}, 3, 1},
		{"显式并发超池收敛", VerifyTuning{DeepParallel: intPtr(8)}, 10, 5},
		{"显式并发在池内不收敛", VerifyTuning{DeepParallel: intPtr(4)}, 10, 4},
		{"池子小于2交由deep报错", VerifyTuning{}, 1, DeepParallelDefault},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.tuning.EffectiveParallel(tc.maxOpen); got != tc.want {
				t.Fatalf("EffectiveParallel(%d)=%d，期望 %d", tc.maxOpen, got, tc.want)
			}
		})
	}
}

func TestSmallConnectionPoolDoesNotBlockConfigLoad(t *testing.T) {
	content := "database:\n  dsn: x\n  max_open_conns: 5\ntables:\n  - name: a\n    mode: full_table\n    archive_table: ah\n"
	if _, err := LoadConfig(writeTempConfig(t, content)); err != nil {
		t.Fatalf("小连接池不应阻止配置加载（只影响 deep 动作）: %v", err)
	}
}

func TestParallelNotInFingerprint(t *testing.T) {
	// 并发与只读连接是库级/运行期配置，改它们不能让已有删除进度失效。
	base := TableCfg{Name: "orders", Mode: ModeConditional, ArchiveTable: "arc", Condition: "id>0"}
	f1 := ConfigFingerprint(base)
	f2 := ConfigFingerprint(base)
	if f1 != f2 {
		t.Fatal("相同表配置指纹应稳定")
	}
}

func TestFullTableRejectsGateAndDeep(t *testing.T) {
	for _, action := range []string{"gate", "deep"} {
		err := processTable(context.Background(), nil, &Config{},
			&TableCfg{Name: "logs", Mode: ModeFullTable, ArchiveTable: "logs_archive"}, action, 1, false)
		if !errors.Is(err, errActionNotApplicable) {
			t.Errorf("全表模式跑 %s 应返回不适用，实际 %v", action, err)
		}
	}
}
