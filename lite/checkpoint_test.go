package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestJudgePendingPurge(t *testing.T) {
	// 没有未确认批次：不进入恢复流程。
	if rec, err := JudgePendingPurge(&Checkpoint{Stage: "purging", PurgeLastKey: 100}, 0); err != nil || rec.HasPending {
		t.Fatalf("无意图时不应触发恢复: %+v err=%v", rec, err)
	}

	cp := &Checkpoint{
		Stage: "purging", PurgeLastKey: 100, PurgeDeleted: 50,
		PurgePendingFrom: 100, PurgePendingTo: 200, PurgePendingRows: 30,
	}
	// 区间内已无剩余行：这批确实删掉了，进度推到 200，累计行数补上 30。
	rec, err := JudgePendingPurge(cp, 0)
	if err != nil {
		t.Fatalf("已删场景不应报错: %v", err)
	}
	if !rec.HasPending || !rec.Applied || rec.StartKey != 200 || rec.Deleted != 80 {
		t.Fatalf("已删场景恢复结果不对: %+v", rec)
	}
	// 剩余行数等于计划行数：完全没删，进度保持原样，重试这一批。
	rec, err = JudgePendingPurge(cp, 30)
	if err != nil {
		t.Fatalf("未删场景不应报错: %v", err)
	}
	if !rec.HasPending || rec.Applied || rec.StartKey != 0 || rec.Deleted != 0 {
		t.Fatalf("未删场景应保持原进度: %+v", rec)
	}
	// 介于两者之间：可能有外部写入，不能猜。
	if _, err := JudgePendingPurge(cp, 12); err == nil {
		t.Fatal("部分剩余应拒绝自动判定")
	} else if !strings.Contains(err.Error(), "无法自动判定") {
		t.Fatalf("错误信息应说明无法自动判定: %v", err)
	}
	// 区间本身不合法：直接报错。
	bad := &Checkpoint{PurgePendingFrom: 200, PurgePendingTo: 100, PurgePendingRows: 5}
	if _, err := JudgePendingPurge(bad, 0); err == nil {
		t.Fatal("区间倒置应报错")
	} else if !strings.Contains(err.Error(), "(200, 100]") {
		t.Fatalf("区间异常文案应使用左开右闭记法 (From, To]: %v", err)
	}
}

// 回归场景：purge 死在 DELETE 已提交、确认落盘之前时，进度文件里有已生效但未确认的
// 意图，PurgeLastKey 还停在这批之前。sample 的抽样起点必须越过这批已删主键
// （推到批次终点），否则抽中就会误报"主键在源表中不存在"。
func TestSampleStartKeyWithPending(t *testing.T) {
	cp := &Checkpoint{
		Stage: "purging", PurgeLastKey: 100, PurgeDeleted: 50,
		PurgePendingFrom: 100, PurgePendingTo: 200, PurgePendingRows: 30,
	}
	applied := PurgeRecovery{HasPending: true, Applied: true, StartKey: 200, Deleted: 80}
	// 已生效：起点推到批次终点 200，而不是停留在 PurgeLastKey 100。
	if got := SampleStartKeyWithPending(cp, applied, 100); got != 200 {
		t.Fatalf("意图已生效时起点应推到批次终点 200，实际 %d", got)
	}
	// 未生效：批次还没删，源表还有这些行，抽到是安全的，保持原起点。
	notApplied := PurgeRecovery{HasPending: true, Applied: false}
	if got := SampleStartKeyWithPending(cp, notApplied, 100); got != 100 {
		t.Fatalf("意图未生效时应保持原起点 100，实际 %d", got)
	}
	// 没有未确认批次：保持原起点。
	none := &Checkpoint{Stage: "purging", PurgeLastKey: 100}
	if got := SampleStartKeyWithPending(none, applied, 100); got != 100 {
		t.Fatalf("无意图时应保持原起点 100，实际 %d", got)
	}
	// 进度文件缺失：保持原起点。
	if got := SampleStartKeyWithPending(nil, applied, 100); got != 100 {
		t.Fatalf("无进度文件时应保持原起点 100，实际 %d", got)
	}
}

func TestCheckpointRoundTrip(t *testing.T) {
	dir := t.TempDir()
	cp := &Checkpoint{
		Fingerprint: "abc123",
		Table:       "orders",
		LastKey:     9000000,
		RowsDone:    12345,
		Stage:       "copied",
	}
	if err := SaveCheckpoint(dir, "orders", cp); err != nil {
		t.Fatalf("保存失败: %v", err)
	}
	got, err := LoadCheckpoint(dir, "orders")
	if err != nil {
		t.Fatalf("读取失败: %v", err)
	}
	if got == nil || *got != *cp {
		t.Fatalf("往返不一致: 期望 %+v，实际 %+v", cp, got)
	}
	// 临时文件应已清理。
	tmp := filepath.Join(dir, "cp_orders.json.tmp")
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Fatal("临时文件应被改名清理")
	}
}

func TestLoadCheckpointMissing(t *testing.T) {
	got, err := LoadCheckpoint(t.TempDir(), "missing")
	if err != nil {
		t.Fatalf("不存在不应报错: %v", err)
	}
	if got != nil {
		t.Fatalf("不存在应返回 nil: %+v", got)
	}
}

func TestJudgeCheckpointResumable(t *testing.T) {
	cp := &Checkpoint{Fingerprint: "aaa"}
	if err := JudgeCheckpointResumable(cp, "aaa"); err != nil {
		t.Fatalf("指纹一致应允许续跑: %v", err)
	}
	if err := JudgeCheckpointResumable(cp, "bbb"); err == nil {
		t.Fatal("指纹不一致应拒绝续跑")
	}
	if err := JudgeCheckpointResumable(nil, "bbb"); err != nil {
		t.Fatalf("无进度文件应允许全新开始: %v", err)
	}
}

func TestForceAuditRoundTrip(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2026, 11, 27, 16, 0, 0, 0, time.FixedZone("CST", 8*3600))
	if err := RecordForce(dir, "orders", ForceScenePurgeSampling, "fp1", at); err != nil {
		t.Fatalf("写审计失败: %v", err)
	}
	records, err := LoadForceAudit(dir, "orders")
	if err != nil || len(records) != 1 {
		t.Fatalf("读取审计失败: %+v err=%v", records, err)
	}
	if records[0].Scene != ForceScenePurgeSampling || records[0].Fingerprint != "fp1" ||
		!strings.Contains(records[0].At, "2026-11-27T16:00:00") {
		t.Fatalf("审计内容不对: %+v", records[0])
	}
	// 临时文件应已改名清理。
	if _, err := os.Stat(filepath.Join(dir, "force_orders.json.tmp")); !os.IsNotExist(err) {
		t.Fatal("临时审计文件应被改名清理")
	}
	// 再次放行是追加，不是覆盖。
	if err := RecordForce(dir, "orders", ForceSceneUniqueIndex, "fp2", at.Add(time.Hour)); err != nil {
		t.Fatalf("追加审计失败: %v", err)
	}
	records, err = LoadForceAudit(dir, "orders")
	if err != nil || len(records) != 2 {
		t.Fatalf("应追加而非覆盖: %+v err=%v", records, err)
	}
	// 没有审计文件的表：返回 nil，不报错。
	got, err := LoadForceAudit(dir, "missing")
	if err != nil || got != nil {
		t.Fatalf("无审计文件应返回 nil: %+v err=%v", got, err)
	}
}

func TestForceAuditNoticeDoesNotGrant(t *testing.T) {
	records := []ForceRecord{{Scene: ForceScenePurgeSampling, Fingerprint: "fp1", At: "2026-11-27T16:00:00+08:00"}}
	// 同场景同指纹：给出提示，但明确说明不会自动沿用。
	notice := ForceAuditNotice(records, ForceScenePurgeSampling, "fp1")
	if !strings.Contains(notice, "仍需显式加 -force") || !strings.Contains(notice, "2026-11-27") {
		t.Fatalf("提示应点明历史时间与仍需显式放行: %s", notice)
	}
	// 场景或指纹不同：不提示，避免误导。
	if ForceAuditNotice(records, ForceSceneUniqueIndex, "fp1") != "" ||
		ForceAuditNotice(records, ForceScenePurgeSampling, "fp2") != "" {
		t.Fatal("场景或指纹不一致时不应提示曾放行")
	}
}

func TestConfigFingerprintSensitivity(t *testing.T) {
	base := TableCfg{Name: "orders", Mode: ModeConditional, ArchiveTable: "orders_archive", Condition: "id>1", BatchSize: 100}
	f1 := ConfigFingerprint(base)
	if f1 == "" || len(f1) != 16 {
		t.Fatalf("指纹格式不对: %s", f1)
	}
	// 条件变化必须改变指纹。
	changed := base
	changed.Condition = "id>2"
	if ConfigFingerprint(changed) == f1 {
		t.Fatal("条件变化应改变指纹")
	}
	// 校验字段变化必须改变指纹。
	changed2 := base
	changed2.Verify.NumericFields = []string{"amount"}
	if ConfigFingerprint(changed2) == f1 {
		t.Fatal("校验字段变化应改变指纹")
	}
}

func TestShouldSkipWhenPurged(t *testing.T) {
	// 只有 purged 且指纹一致才算删除完成。sample 与 purge 共用此判定，
	// 避免配置改过之后 sample 仍按旧进度跳过并误报"源表已无数据"。
	if ShouldSkipWhenPurged(nil, "fp") {
		t.Fatal("无进度文件不应跳过")
	}
	if ShouldSkipWhenPurged(&Checkpoint{Stage: "purged", Fingerprint: "fp"}, "fp") != true {
		t.Fatal("purged 且指纹一致应跳过")
	}
	if ShouldSkipWhenPurged(&Checkpoint{Stage: "purged", Fingerprint: "old"}, "fp") {
		t.Fatal("指纹不一致不应跳过")
	}
	if ShouldSkipWhenPurged(&Checkpoint{Stage: "purging", Fingerprint: "fp"}, "fp") {
		t.Fatal("删除进行中不应跳过")
	}
}

// TestJudgeProgressStages 覆盖方案 3.2 的统一断点语义：
// sample、gate、deep、verify、purge 必须对同一份进度文件给出同一套解释。
func TestJudgeProgressStages(t *testing.T) {
	const fp = "fp123"

	t.Run("无进度文件从头校验", func(t *testing.T) {
		v, err := JudgeProgress(nil, fp)
		if err != nil || v.StartKey != 0 || v.Skip || v.Resuming {
			t.Fatalf("无进度应从头校验: %+v err=%v", v, err)
		}
	})

	t.Run("copied 不使用删除游标", func(t *testing.T) {
		v, err := JudgeProgress(&Checkpoint{Fingerprint: fp, Stage: "copied", LastKey: 900}, fp)
		if err != nil || v.StartKey != 0 || v.Skip || v.Resuming {
			t.Fatalf("搬运阶段不应使用删除游标: %+v err=%v", v, err)
		}
	})

	t.Run("copied 指纹不一致不阻断只读校验", func(t *testing.T) {
		// 搬运不改动源表，没有删除游标可用，从 0 做只读校验是安全的。
		v, err := JudgeProgress(&Checkpoint{Fingerprint: "old", Stage: "copied", LastKey: 900}, fp)
		if err != nil || v.StartKey != 0 || v.Skip || v.Resuming {
			t.Fatalf("copied 指纹不一致不应报错、也不应跳过: %+v err=%v", v, err)
		}
	})

	t.Run("purging 指纹一致按游标续校验", func(t *testing.T) {
		v, err := JudgeProgress(&Checkpoint{Fingerprint: fp, Stage: "purging", PurgeLastKey: 5000, PurgeDeleted: 100}, fp)
		if err != nil {
			t.Fatalf("指纹一致不应报错: %v", err)
		}
		if !v.Resuming || v.StartKey != 5000 || v.DeletedBefore != 100 || v.Skip {
			t.Fatalf("purging 应沿用删除游标: %+v", v)
		}
	})

	t.Run("purging 指纹不一致报错停止", func(t *testing.T) {
		_, err := JudgeProgress(&Checkpoint{Fingerprint: "old", Stage: "purging", PurgeLastKey: 5000}, fp)
		if err == nil {
			t.Fatal("purging 指纹不一致必须报错，不能默认从头校验")
		}
		if !strings.Contains(err.Error(), "不一致") {
			t.Fatalf("错误信息应说明指纹不一致: %v", err)
		}
	})

	t.Run("purging 负值进度报错停止", func(t *testing.T) {
		for _, bad := range []*Checkpoint{
			{Fingerprint: fp, Stage: "purging", PurgeLastKey: -1},
			{Fingerprint: fp, Stage: "purging", PurgeDeleted: -1},
		} {
			if _, err := JudgeProgress(bad, fp); err == nil {
				t.Fatalf("负值进度必须报错，不猜测起点: %+v", bad)
			}
		}
	})

	t.Run("purged 指纹一致声明完成并跳过", func(t *testing.T) {
		v, err := JudgeProgress(&Checkpoint{Fingerprint: fp, Stage: "purged"}, fp)
		if err != nil || !v.Skip {
			t.Fatalf("purged 指纹一致应跳过: %+v err=%v", v, err)
		}
	})

	t.Run("purged 指纹不一致报错停止", func(t *testing.T) {
		_, err := JudgeProgress(&Checkpoint{Fingerprint: "old", Stage: "purged"}, fp)
		if err == nil {
			t.Fatal("purged 指纹不一致必须报错，不能声明源表已无数据")
		}
		if !strings.Contains(err.Error(), "不能据此声明源表已无数据") {
			t.Fatalf("错误信息应说明不能声明删除完成: %v", err)
		}
	})

	t.Run("未知阶段按无删除进度处理", func(t *testing.T) {
		v, err := JudgeProgress(&Checkpoint{Fingerprint: fp, Stage: "whatever", PurgeLastKey: 5000}, fp)
		if err != nil || v.StartKey != 0 || v.Skip || v.Resuming {
			t.Fatalf("未知阶段不猜语义，应从头校验: %+v err=%v", v, err)
		}
	})
}

// TestJudgePurgeProgressDelegatesToJudgeProgress 确认 purge 与只读校验共用同一套判定：
// purged 指纹不一致时 purge 也必须报错，不能像以前那样从头再走一遍删除流程。
func TestJudgePurgeProgressDelegatesToJudgeProgress(t *testing.T) {
	const fp = "fp123"

	p, err := JudgePurgeProgress(&Checkpoint{Fingerprint: fp, Stage: "purging", PurgeLastKey: 5000, PurgeDeleted: 100}, fp)
	if err != nil || !p.Resuming || p.StartKey != 5000 || p.DeletedBefore != 100 {
		t.Fatalf("删除中断应可续跑: %+v err=%v", p, err)
	}
	if _, err := JudgePurgeProgress(&Checkpoint{Fingerprint: "old", Stage: "purged"}, fp); err == nil {
		t.Fatal("purged 指纹不一致时 purge 也应报错，不能从头重删")
	}
	if _, err := JudgePurgeProgress(&Checkpoint{Fingerprint: fp, Stage: "purged"}, fp); err != nil {
		t.Fatalf("purged 指纹一致应由调用方按跳过处理: %v", err)
	}
}

// TestJudgePendingStage 覆盖"未确认删除批次"的阶段合法性：
// 删除意图只在 purging 阶段产生，其他阶段带着 pending 字段属进度文件异常，必须报错停下。
func TestJudgePendingStage(t *testing.T) {
	// 没有进度、没有未确认批次：都不算异常。
	if err := JudgePendingStage(nil); err != nil {
		t.Fatalf("无进度文件不应报错: %v", err)
	}
	if err := JudgePendingStage(&Checkpoint{Stage: "purging", PurgeLastKey: 100}); err != nil {
		t.Fatalf("没有未确认批次不应报错: %v", err)
	}
	// purging 阶段带意图：合法。
	ok := &Checkpoint{
		Stage: "purging", PurgeLastKey: 100, PurgeDeleted: 50,
		PurgePendingFrom: 100, PurgePendingTo: 200, PurgePendingRows: 30,
	}
	if err := JudgePendingStage(ok); err != nil {
		t.Fatalf("purging 阶段带未确认批次应放行: %v", err)
	}
	// 其他阶段带意图：报错，且错误信息要带出阶段、区间与行数，便于人工核对。
	for _, stage := range []string{"copied", "purged", "", "unknown"} {
		bad := &Checkpoint{
			Stage: stage, PurgeLastKey: 100, PurgeDeleted: 50,
			PurgePendingFrom: 100, PurgePendingTo: 200, PurgePendingRows: 30,
		}
		err := JudgePendingStage(bad)
		if err == nil {
			t.Fatalf("阶段 %q 带着未确认删除批次应报错停下", stage)
		}
		for _, want := range []string{"purging", "(100, 200]", "30 行"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("阶段 %q 的错误信息应包含 %q，得到 %v", stage, want, err)
			}
		}
	}
}

// TestResolveVerifyStartRejectsPendingOutsidePurging 确认未确认删除批次只在 purging 阶段恢复：
// 非 purging 阶段带着意图字段属进度文件异常，必须报错停下交人工核对，
// 既不能当作不存在直接跳过（会让校验起点压在已删区间上），也不得去查库核对
// （此处 db 为 nil，一旦查库立即 panic）。
func TestResolveVerifyStartRejectsPendingOutsidePurging(t *testing.T) {
	dir := t.TempDir()
	cfg := &Config{Checkpoint: CheckpointCfg{Dir: dir}}
	tcfg := &TableCfg{Name: "orders", Mode: ModeConditional, ArchiveTable: "orders_archive", Condition: "id>0"}

	cp := &Checkpoint{
		Fingerprint: ConfigFingerprint(*tcfg), Stage: "copied", LastKey: 900,
		PurgePendingFrom: 100, PurgePendingTo: 200, PurgePendingRows: 30,
	}
	if err := SaveCheckpoint(dir, tcfg.Name, cp); err != nil {
		t.Fatalf("写进度失败: %v", err)
	}
	v, err := resolveVerifyStart(context.Background(), nil, cfg, tcfg, "id")
	if err == nil {
		t.Fatalf("copied 阶段带着未确认删除批次应报错停下，得到 %+v", v)
	}
	if !strings.Contains(err.Error(), "阶段为 copied") {
		t.Fatalf("错误信息应点明异常阶段: %v", err)
	}
}

// TestPendingRecoveryNotice 覆盖未确认批次的恢复提示：
// 只读校验命令复用同一套恢复判定但不写进度文件，文案不得让人以为进度已被改写。
func TestPendingRecoveryNotice(t *testing.T) {
	cp := &Checkpoint{
		Stage: "purging", PurgeLastKey: 100, PurgeDeleted: 50,
		PurgePendingFrom: 100, PurgePendingTo: 200, PurgePendingRows: 30,
	}
	applied := PurgeRecovery{HasPending: true, Applied: true, StartKey: 200, Deleted: 80}

	// purge：恢复结果会被后续落盘真正写回，保留"进度推进"口径。
	purgeNotice := PendingRecoveryNotice("orders", cp, applied, true)
	if !strings.Contains(purgeNotice, "进度推进到主键 200") {
		t.Fatalf("purge 落盘场景应说明进度推进: %s", purgeNotice)
	}

	// 只读校验：不落盘，必须明说，且不得出现"进度推进"这类已持久化的说法。
	readOnly := PendingRecoveryNotice("orders", cp, applied, false)
	if strings.Contains(readOnly, "进度推进") {
		t.Fatalf("只读校验不得打印像已持久化的文案: %s", readOnly)
	}
	for _, want := range []string{"orders", "(100, 200]", "30 行", "跳过主键 200", "不修改进度文件"} {
		if !strings.Contains(readOnly, want) {
			t.Fatalf("只读提示应包含 %q，得到 %s", want, readOnly)
		}
	}

	// 未生效：两种调用方文案一致，都说明按原进度继续。
	notApplied := PurgeRecovery{HasPending: true, Applied: false}
	for _, persist := range []bool{true, false} {
		got := PendingRecoveryNotice("orders", cp, notApplied, persist)
		if !strings.Contains(got, "未生效") || !strings.Contains(got, "按原进度继续") {
			t.Fatalf("persist=%v 的未生效文案不对: %s", persist, got)
		}
	}

	// 没有未确认批次：不产生任何提示。
	if got := PendingRecoveryNotice("orders", &Checkpoint{Stage: "purging"}, PurgeRecovery{}, true); got != "" {
		t.Fatalf("无未确认批次时不应有提示: %s", got)
	}
	if got := PendingRecoveryNotice("orders", nil, applied, true); got != "" {
		t.Fatalf("无进度文件时不应有提示: %s", got)
	}
}

// TestPurgeDoneNoticeDoesNotSuggestRedo 确认"删除已完成"的提示不再建议删除进度文件重来：
// 已删除的数据不会回到源表，那样建议会让人把两侧永久对不上。
func TestPurgeDoneNoticeDoesNotSuggestRedo(t *testing.T) {
	notice := PurgeDoneNotice("orders", "抽样")
	if strings.Contains(notice, "请删除进度文件") || strings.Contains(notice, "删除进度文件重来") {
		t.Fatalf("提示不得再建议删除进度文件重来: %s", notice)
	}
	for _, want := range []string{"orders", "抽样无需再跑", "已删除的数据不会回到源表", "发起新的迁移任务"} {
		if !strings.Contains(notice, want) {
			t.Fatalf("提示应包含 %q，得到 %s", want, notice)
		}
	}
}
