package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSafeFileComponent(t *testing.T) {
	// 合法标识符原样返回，保持既有文件名格式。
	for _, s := range []string{"orders", "t_2024", "a1", "_x"} {
		if got := safeFileComponent(s); got != s {
			t.Fatalf("合法标识符应原样返回，%q 实际 %q", s, got)
		}
	}
	// 路径分隔符、点、空格等必须转义，不能原样进入文件名。
	for _, s := range []string{"../etc/passwd", "a/b", "a\\b", "..", "a b"} {
		got := safeFileComponent(s)
		if strings.ContainsAny(got, "/\\. ") {
			t.Fatalf("%q 转义后仍含路径/保留字符: %q", s, got)
		}
	}
	if got := safeFileComponent(""); got == "" || strings.ContainsAny(got, "/\\") {
		t.Fatalf("空表名应给出可见占位且不含路径字符: %q", got)
	}
	// 不同输入不应因转义撞名。
	if safeFileComponent("a/b") == safeFileComponent("a_2Fb") {
		t.Fatal("转义结果不应与合法标识符撞名")
	}
	// 各类文件名都必须经过转义：用危险表名验证路径不会逃出目录。
	dir := t.TempDir()
	evil := "../evil"
	for label, p := range map[string]string{
		"确认文件": manualConfirmPath(dir, evil),
		"进度文件": checkpointPath(dir, evil),
		"审计文件": forceAuditPath(dir, evil),
	} {
		if filepath.Dir(p) != dir {
			t.Fatalf("%s路径逃出目录: %s", label, p)
		}
	}
}

func TestForceAuditRecordLimit(t *testing.T) {
	dir := t.TempDir()
	// 预填到上限，再写一条必须报错且不留半截记录。
	records := make([]ForceRecord, maxForceAuditRecords)
	data, err := json.Marshal(records)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(forceAuditPath(dir, "orders"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := RecordForce(dir, "orders", ForceScenePurgeSampling, "fp", time.Now()); err == nil ||
		!strings.Contains(err.Error(), "上限") {
		t.Fatalf("审计满额应拒绝追加并提示上限，实际 %v", err)
	}
	got, err := LoadForceAudit(dir, "orders")
	if err != nil || len(got) != maxForceAuditRecords {
		t.Fatalf("拒绝追加时不应改动原记录: len=%d err=%v", len(got), err)
	}
}

func TestConfirmTemplateItemLimit(t *testing.T) {
	dir := t.TempDir()
	// 预填到上限的确认项，合并新项时必须拒绝且不落盘。
	conf := ManualConfirmation{
		Table: "orders", Fingerprint: "fp", ConfirmedBy: "tester",
		Items: make(map[string]bool, maxConfirmItems),
		Guide: make(map[string]string, maxConfirmItems),
	}
	for i := 0; i < maxConfirmItems; i++ {
		id := "old" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		conf.Items[id] = true
		conf.Guide[id] = "old"
	}
	data, err := json.Marshal(conf)
	if err != nil {
		t.Fatal(err)
	}
	path := manualConfirmPath(dir, "orders")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	newItems := []ManualItem{{ID: "new_item", Title: "新项", How: "核实"}}
	if _, err := WriteConfirmTemplate(dir, "orders", "fp", newItems); err == nil ||
		!strings.Contains(err.Error(), "上限") {
		t.Fatalf("确认文件满额应拒绝合并并提示上限，实际 %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(data) {
		t.Fatal("拒绝合并时不应改动原确认文件")
	}
}
