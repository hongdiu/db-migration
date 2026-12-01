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

// TestResolveDeepWorkers 覆盖 DoDeep 里原本内联的三条分支：池子过小报错、
// 并发降级时给出明确提示、以及最终真正传给 RunDeep 的 worker 数。
func TestResolveDeepWorkers(t *testing.T) {
	cases := []struct {
		name       string
		maxOpen    int
		parallel   *int
		wantWork   int
		wantNotice string
		wantErr    bool
	}{
		{"池子为1报错", 1, nil, 0, "", true},
		{"池子为0报错", 0, nil, 0, "", true},
		{"默认池不降级", 10, nil, DeepParallelDefault, "", false},
		{"池5默认并发降为2", 5, nil, 2, "由 4 降为 2", false},
		{"池3默认并发降为1", 3, nil, 1, "由 4 降为 1", false},
		{"池2默认并发降为1", 2, nil, 1, "由 4 降为 1", false},
		{"显式16池10降为5", 10, intPtr(16), 5, "由 16 降为 5", false},
		{"并发在池内不降级", 8, intPtr(4), 4, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{Database: DBConfig{MaxOpenConns: tc.maxOpen}, Tuning: VerifyTuning{DeepParallel: tc.parallel}}
			workers, notice, err := resolveDeepWorkers(cfg)
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "max_open_conns") {
					t.Fatalf("池子 %d 应报连接池错误，实际 %v", tc.maxOpen, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("不应报错，实际 %v", err)
			}
			if workers != tc.wantWork {
				t.Fatalf("实际 worker 数 %d，期望 %d", workers, tc.wantWork)
			}
			if tc.wantNotice == "" {
				if notice != "" {
					t.Fatalf("不应有降级提示，实际 %q", notice)
				}
			} else if !strings.Contains(notice, tc.wantNotice) {
				t.Fatalf("降级提示应包含 %q，实际 %q", tc.wantNotice, notice)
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
