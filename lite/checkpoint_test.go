package main

import (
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
