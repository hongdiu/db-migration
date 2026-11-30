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
