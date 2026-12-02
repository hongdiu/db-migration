// 生产预检的纯判定函数测试。探测与数据库交互不做集成测试，
// 判定逻辑全部抽成纯函数在这里覆盖全部分支。
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestJudgeInboundFKRules(t *testing.T) {
	// 无外键：直接通过。
	if s, d, id := JudgeInboundFKRules(nil); s != PreflightPass || id != "" {
		t.Fatalf("无外键应通过且不需要人工确认，实际 %s / %q / %q", s, d, id)
	}
	// CASCADE / SET NULL：一票否决，不给人工出口。
	for _, rule := range []string{"CASCADE", "SET NULL"} {
		rules := []FKRule{{ChildTable: "order_item", ConstraintName: "fk_item_order", DeleteRule: rule}}
		s, d, id := JudgeInboundFKRules(rules)
		if s != PreflightFail || id != "" {
			t.Fatalf("删除规则 %s 应一票否决且无人工出口，实际 %s / %q", rule, s, id)
		}
		if !strings.Contains(d, "order_item") {
			t.Fatalf("否决说明应指出子表名，实际 %q", d)
		}
	}
	// RESTRICT / NO ACTION：需人工协调确认。
	for _, rule := range []string{"RESTRICT", "NO ACTION"} {
		rules := []FKRule{{ChildTable: "order_item", ConstraintName: "fk_item_order", DeleteRule: rule}}
		s, _, id := JudgeInboundFKRules(rules)
		if s != PreflightManual || id != ManualRestrictedFK.ID {
			t.Fatalf("删除规则 %s 应转人工确认（%s），实际 %s / %q", rule, ManualRestrictedFK.ID, s, id)
		}
	}
	// 混合场景：任一级联外键即一票否决，不能被其他规则稀释。
	mixed := []FKRule{
		{ChildTable: "a", ConstraintName: "fk_a", DeleteRule: "RESTRICT"},
		{ChildTable: "b", ConstraintName: "fk_b", DeleteRule: "CASCADE"},
	}
	if s, _, _ := JudgeInboundFKRules(mixed); s != PreflightFail {
		t.Fatalf("混合场景中级联外键应主导判定为一票否决，实际 %s", s)
	}
}

func TestJudgeDeleteTriggers(t *testing.T) {
	if s, _, id := JudgeDeleteTriggers(nil); s != PreflightPass || id != "" {
		t.Fatalf("无触发器应通过，实际 %s / %q", s, id)
	}
	// DELETE 触发器：purge 删除会触发，需人工评估。
	del := []TriggerInfo{{Name: "trg_audit", Timing: "AFTER", Event: "DELETE"}}
	if s, d, id := JudgeDeleteTriggers(del); s != PreflightManual || id != ManualDeleteTrigger.ID || !strings.Contains(d, "trg_audit") {
		t.Fatalf("DELETE 触发器应转人工确认，实际 %s / %q / %q", s, d, id)
	}
	// INSERT/UPDATE 触发器不受删除影响：通过并如实提示。
	other := []TriggerInfo{
		{Name: "trg_ins", Timing: "BEFORE", Event: "INSERT"},
		{Name: "trg_upd", Timing: "AFTER", Event: "UPDATE"},
	}
	if s, d, id := JudgeDeleteTriggers(other); s != PreflightPass || id != "" || !strings.Contains(d, "trg_ins") {
		t.Fatalf("非 DELETE 触发器应通过并提示，实际 %s / %q / %q", s, d, id)
	}
	// 大小写不敏感：delete 也算 DELETE 事件。
	lower := []TriggerInfo{{Name: "trg_del", Timing: "BEFORE", Event: "delete"}}
	if s, _, id := JudgeDeleteTriggers(lower); s != PreflightManual || id != ManualDeleteTrigger.ID {
		t.Fatalf("事件名应大小写不敏感，实际 %s / %q", s, id)
	}
}

func TestJudgeNumericCoverage(t *testing.T) {
	// 全覆盖：通过。
	if s, _, id := JudgeNumericCoverage([]string{"amount", "fee"}, []string{"amount", "fee"}); s != PreflightPass || id != "" {
		t.Fatalf("全覆盖应通过，实际 %s / %q", s, id)
	}
	// 无数值列：通过。
	if s, _, id := JudgeNumericCoverage(nil, nil); s != PreflightPass || id != "" {
		t.Fatalf("无数值列应通过，实际 %s / %q", s, id)
	}
	// 漏配：转人工，列出漏配列名。
	s, d, id := JudgeNumericCoverage([]string{"amount", "status_code", "count"}, []string{"amount"})
	if s != PreflightManual || id != ManualNumericColumns.ID {
		t.Fatalf("漏配应转人工确认，实际 %s / %q", s, id)
	}
	for _, want := range []string{"status_code", "count"} {
		if !strings.Contains(d, want) {
			t.Fatalf("说明应列出漏配列 %s，实际 %q", want, d)
		}
	}
	// 列名精确匹配：amount 已配、Amount 未配时，Amount 算漏配（与 buildReviewFields 口径一致）。
	if _, d, _ := JudgeNumericCoverage([]string{"Amount"}, []string{"amount"}); !strings.Contains(d, "Amount") {
		t.Fatalf("列名应精确匹配，未配置的 Amount 应算漏配，实际 %q", d)
	}
}

func TestJudgeCheckpointFingerprintForPreflight(t *testing.T) {
	if s, _ := JudgeCheckpointFingerprint(nil, "fp"); s != PreflightPass {
		t.Fatalf("无进度文件应通过，实际 %s", s)
	}
	cp := &Checkpoint{Fingerprint: "old", Stage: "copied", RowsDone: 100}
	if s, d := JudgeCheckpointFingerprint(cp, "new"); s != PreflightFail || !strings.Contains(d, "old") {
		t.Fatalf("指纹不一致应一票否决，实际 %s / %q", s, d)
	}
	cp.Fingerprint = "new"
	if s, d := JudgeCheckpointFingerprint(cp, "new"); s != PreflightPass || !strings.Contains(d, "copied") {
		t.Fatalf("指纹一致应通过，实际 %s / %q", s, d)
	}
}

func TestBuildKeyOverflowCheckQuery(t *testing.T) {
	if q := BuildKeyOverflowCheckQuery("orders", "", "id"); !strings.Contains(q, "`id` > 9223372036854775807") || !strings.Contains(q, "`orders`") {
		t.Fatalf("无条件时 SQL 不符合预期: %s", q)
	}
	q := BuildKeyOverflowCheckQuery("orders", "created_at < '2025-01-01'", "id")
	if !strings.Contains(q, "(created_at < '2025-01-01') AND") {
		t.Fatalf("有条件时应拼进 WHERE: %s", q)
	}
}

func TestJudgeManualConfirmation(t *testing.T) {
	required := []ManualItem{ManualFreezeWrites, ManualArchiveBackup}
	fingerprint := "fp123"

	// 缺文件：拒绝。
	if err := JudgeManualConfirmation(nil, fingerprint, required); err == nil {
		t.Fatal("确认文件不存在应拒绝")
	}
	// 指纹不符：拒绝，确认结果不能沿用。
	conf := &ManualConfirmation{Fingerprint: "old_fp", ConfirmedBy: "张三",
		ConfirmedAt: "2026-11-30T10:00:00+08:00", Items: map[string]bool{
			ManualFreezeWrites.ID: true, ManualArchiveBackup.ID: true}}
	if err := JudgeManualConfirmation(conf, fingerprint, required); err == nil || !strings.Contains(err.Error(), "指纹") {
		t.Fatalf("指纹不符应拒绝并说明原因，实际 %v", err)
	}
	// 匿名（无确认人）：拒绝。
	conf.Fingerprint = fingerprint
	conf.ConfirmedBy = ""
	if err := JudgeManualConfirmation(conf, fingerprint, required); err == nil || !strings.Contains(err.Error(), "confirmed_by") {
		t.Fatalf("缺确认人应拒绝，实际 %v", err)
	}
	// 有未确认项：拒绝并列出事项。
	conf.ConfirmedBy = "张三"
	conf.Items[ManualArchiveBackup.ID] = false
	err := JudgeManualConfirmation(conf, fingerprint, required)
	if err == nil || !strings.Contains(err.Error(), ManualArchiveBackup.Title) {
		t.Fatalf("未确认项应拒绝并指出事项，实际 %v", err)
	}
	// map 缺 key 等价于未确认。
	conf2 := &ManualConfirmation{Fingerprint: fingerprint, ConfirmedBy: "张三",
		ConfirmedAt: "2026-11-30T10:00:00+08:00",
		Items:       map[string]bool{ManualFreezeWrites.ID: true}}
	if err := JudgeManualConfirmation(conf2, fingerprint, required); err == nil {
		t.Fatal("确认文件缺项应拒绝")
	}
	// 全部确认：放行。
	conf.Items[ManualArchiveBackup.ID] = true
	if err := JudgeManualConfirmation(conf, fingerprint, required); err != nil {
		t.Fatalf("全部确认应放行，实际 %v", err)
	}
}

func TestJudgeManualConfirmationRequiresConfirmedAt(t *testing.T) {
	required := []ManualItem{ManualFreezeWrites}
	fingerprint := "fp123"
	conf := &ManualConfirmation{
		Fingerprint: fingerprint,
		ConfirmedBy: "李四",
		Items:       map[string]bool{ManualFreezeWrites.ID: true},
	}
	// 缺确认时间：拒绝。
	if err := JudgeManualConfirmation(conf, fingerprint, required); err == nil || !strings.Contains(err.Error(), "confirmed_at") {
		t.Fatalf("缺 confirmed_at 应拒绝，实际 %v", err)
	}
	// 随手写的字符串：拒绝。
	conf.ConfirmedAt = "昨天"
	if err := JudgeManualConfirmation(conf, fingerprint, required); err == nil || !strings.Contains(err.Error(), "confirmed_at") {
		t.Fatalf("confirmed_at 格式不合法应拒绝，实际 %v", err)
	}
	// 不带时区的手写格式也要放行（已有确认文件不必重填）。
	conf.ConfirmedAt = "2026-11-30 10:00:00"
	if err := JudgeManualConfirmation(conf, fingerprint, required); err != nil {
		t.Fatalf("不带时区的确认时间应放行，实际 %v", err)
	}
	// 带时区的完整时间：放行。
	conf.ConfirmedAt = "2026-11-30T10:00:00+08:00"
	if err := JudgeManualConfirmation(conf, fingerprint, required); err != nil {
		t.Fatalf("合法 confirmed_at 应放行，实际 %v", err)
	}
}

func TestWriteConfirmTemplateRejectsBrokenJSON(t *testing.T) {
	dir := t.TempDir()
	required := []ManualItem{ManualFreezeWrites}
	path, err := WriteConfirmTemplate(dir, "orders", "fp123", required)
	if err != nil {
		t.Fatal(err)
	}
	broken := `{"table":"orders","fingerprint":"fp123","confirmed_by":"李四","items":`
	if err := os.WriteFile(path, []byte(broken), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteConfirmTemplate(dir, "orders", "fp123", required); err == nil || !strings.Contains(err.Error(), "不是合法 JSON") {
		t.Fatalf("损坏的确认文件应拒绝覆盖并报错，实际 %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != broken {
		t.Fatalf("拒绝覆盖时不得改写原文件，实际 %s", data)
	}
}

func TestWriteConfirmTemplateIdempotent(t *testing.T) {
	dir := t.TempDir()
	required := []ManualItem{ManualFreezeWrites, ManualCapacity}
	fingerprint := "fp123"

	path, err := WriteConfirmTemplate(dir, "orders", fingerprint, required)
	if err != nil {
		t.Fatalf("生成模板失败: %v", err)
	}
	if !strings.Contains(filepath.Base(path), "confirm_orders") {
		t.Fatalf("确认文件名不符合约定: %s", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取模板失败: %v", err)
	}
	content := string(data)
	if !strings.Contains(content, "\"confirmed_at\": \""+ConfirmTimePlaceholder+"\"") {
		t.Fatalf("模板应预填不可直接通过的 confirmed_at 占位文本 %q，实际: %s", ConfirmTimePlaceholder, content)
	}
	for _, item := range required {
		if !strings.Contains(content, "\""+item.ID+"\": false") {
			t.Fatalf("模板应包含确认项 %s 且初值为 false，实际: %s", item.ID, content)
		}
		if !strings.Contains(content, item.How) {
			t.Fatalf("模板应包含核实方法说明，缺 %s", item.ID)
		}
	}

	// 模拟人工填写：指纹不变时重跑 preflight 不得覆盖已填写内容。
	filled := strings.Replace(content, "\""+ManualFreezeWrites.ID+"\": false", "\""+ManualFreezeWrites.ID+"\": true", 1)
	filled = strings.Replace(filled, "\"confirmed_by\": \"\"", "\"confirmed_by\": \"李四\"", 1)
	if err := os.WriteFile(path, []byte(filled), 0600); err != nil {
		t.Fatalf("写回已填写内容失败: %v", err)
	}
	again, err := WriteConfirmTemplate(dir, "orders", fingerprint, required)
	if err != nil {
		t.Fatalf("重复生成失败: %v", err)
	}
	if again != path {
		t.Fatalf("同指纹重复生成应返回同一路径: %s vs %s", again, path)
	}
	data2, _ := os.ReadFile(path)
	if !strings.Contains(string(data2), "\"confirmed_by\": \"李四\"") {
		t.Fatal("同指纹重复生成不得覆盖人工已填写的内容")
	}

	// 配置变更（指纹不同）：旧文件留档，写新模板。
	newPath, err := WriteConfirmTemplate(dir, "orders", "fp456", required)
	if err != nil {
		t.Fatalf("指纹变更后生成失败: %v", err)
	}
	if newPath != path {
		t.Fatalf("指纹变更后确认文件路径应不变: %s", newPath)
	}
	archived := path + "." + fingerprint
	if _, err := os.Stat(archived); err != nil {
		t.Fatalf("旧确认文件应留档为 %s: %v", archived, err)
	}
	data3, _ := os.ReadFile(path)
	if !strings.Contains(string(data3), "\"fingerprint\": \"fp456\"") {
		t.Fatalf("新模板应绑定新指纹，实际: %s", string(data3))
	}
}

// TestConfirmPlaceholderCannotPassGate 模拟最省事的签字方式：勾选全部项、填确认人，
// 但把模板里预填的确认时间原样留着。审计要求这种文件必须被门禁拒绝。
func TestConfirmPlaceholderCannotPassGate(t *testing.T) {
	dir := t.TempDir()
	fingerprint := "fp123"
	required := []ManualItem{ManualFreezeWrites, ManualCapacity}
	path, err := WriteConfirmTemplate(dir, "orders", fingerprint, required)
	if err != nil {
		t.Fatalf("生成模板失败: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取模板失败: %v", err)
	}
	var conf ManualConfirmation
	if err := json.Unmarshal(data, &conf); err != nil {
		t.Fatalf("解析模板失败: %v", err)
	}
	if conf.ConfirmedAt != ConfirmTimePlaceholder {
		t.Fatalf("模板 confirmed_at 应为占位文本 %q，实际 %q", ConfirmTimePlaceholder, conf.ConfirmedAt)
	}
	// 人工只勾选确认项并填确认人，确认时间保持模板占位值。
	conf.ConfirmedBy = "李四"
	for i := range required {
		conf.Items[required[i].ID] = true
	}
	if err := JudgeManualConfirmation(&conf, fingerprint, required); err == nil || !strings.Contains(err.Error(), "confirmed_at") {
		t.Fatalf("占位确认时间不得放行，实际 %v", err)
	}
	// 改成实际签核时间后应放行（两种格式都支持）。
	for _, at := range []string{"2026-11-30 10:00:00", "2026-11-30T10:00:00+08:00"} {
		conf.ConfirmedAt = at
		if err := JudgeManualConfirmation(&conf, fingerprint, required); err != nil {
			t.Fatalf("填写实际签核时间 %q 后应放行，实际 %v", at, err)
		}
	}
}

func TestWriteConfirmTemplateMergesNewItems(t *testing.T) {
	dir := t.TempDir()
	// 第一次预检只有一项，生成模板并模拟人工签字。
	if _, err := WriteConfirmTemplate(dir, "orders", "fp123", []ManualItem{ManualFreezeWrites}); err != nil {
		t.Fatalf("生成模板失败: %v", err)
	}
	path := manualConfirmPath(dir, "orders")
	filled := `{"table":"orders","fingerprint":"fp123","confirmed_by":"李四","confirmed_at":"2026-11-30T10:00:00+08:00","items":{"freeze_writes":true}}`
	if err := os.WriteFile(path, []byte(filled), 0600); err != nil {
		t.Fatalf("写已签字内容失败: %v", err)
	}

	// 数据库状态变化（如 purge 时出现长事务），第二次预检多出一项：
	// 合并后必须保留已签字的值、确认人与时间，新项初值为 false。
	again, err := WriteConfirmTemplate(dir, "orders", "fp123",
		[]ManualItem{ManualFreezeWrites, ManualLongTrx})
	if err != nil {
		t.Fatalf("合并生成失败: %v", err)
	}
	if again != path {
		t.Fatalf("合并应写回同一路径: %s", again)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取合并结果失败: %v", err)
	}
	content := string(data)
	for _, want := range []string{
		"\"confirmed_by\": \"李四\"",      // 人工填写保留
		"\"freeze_writes\": true",       // 已签字项保留
		"\"long_trx_confirmed\": false", // 新项并入且初值 false
		ManualLongTrx.How,               // 新项附核实方法
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("合并结果应包含 %q，实际:\n%s", want, content)
		}
	}
}

func TestPreflightResultVerdict(t *testing.T) {
	r := &PreflightResult{Items: []PreflightItem{
		{ID: PreflightIDPKShape, Status: PreflightPass},
		// 抽样关闭虽然是一票否决级，但要留给 purge 的原有 -force 门禁处理，HasFail 必须豁免它。
		{ID: PreflightIDSampling, Status: PreflightFail},
		{ID: "x", Status: PreflightManual},
	}}
	if r.HasFail() {
		t.Fatal("仅抽样否决时 HasFail 应为 false（由 purge 原有 -force 门禁处理）")
	}
	if len(r.ManualItems()) != 1 {
		t.Fatalf("ManualItems 应只返回需人工确认项，实际 %d 个", len(r.ManualItems()))
	}
	r.Items = append(r.Items, PreflightItem{ID: PreflightIDInboundFK, Status: PreflightFail})
	if !r.HasFail() {
		t.Fatal("存在非抽样否决项时 HasFail 应为 true")
	}
	if got := r.HardFailItems(); len(got) != 1 || got[0].ID != PreflightIDInboundFK {
		t.Fatalf("HardFailItems 应只返回入向外键一项，实际 %v", got)
	}
}

func TestBuildPreflightReportSections(t *testing.T) {
	required := []ManualItem{ManualFreezeWrites}
	r := &PreflightResult{Table: "orders", Mode: ModeConditional, Fingerprint: "fp123", Items: []PreflightItem{
		{ID: PreflightIDPKShape, Title: "主键形态", Status: PreflightPass, Detail: "单列整型主键 id"},
		{ID: "", Title: ManualFreezeWrites.Title, Status: PreflightManual, Detail: ManualFreezeWrites.How},
	}}
	report := BuildPreflightReport(r, required, "/tmp/confirm_orders.json")
	for _, want := range []string{
		"生产预检报告", "orders", "fp123", "【通过】", "【需人工确认】",
		ManualFreezeWrites.ID, "confirm_orders.json", "1 项",
	} {
		if !strings.Contains(report, want) {
			t.Fatalf("报告应包含 %q，实际:\n%s", want, report)
		}
	}
	// 一票否决场景：报告必须给出禁止执行的结论，且不出现确认文件指引。
	rFail := &PreflightResult{Table: "orders", Mode: ModeConditional, Items: []PreflightItem{
		{ID: PreflightIDInboundFK, Title: "入向外键", Status: PreflightFail, Detail: "级联外键"},
	}}
	bad := BuildPreflightReport(rFail, nil, "")
	if !strings.Contains(bad, "一票否决") || !strings.Contains(bad, "禁止执行") {
		t.Fatalf("否决场景应明确禁止执行，实际:\n%s", bad)
	}
	if strings.Contains(bad, "改为 true") {
		t.Fatal("存在否决项时不应引导人工签字放行")
	}
}

func TestBuildPreflightReportSamplingVerdict(t *testing.T) {
	// 回归：仅抽样关闭时，报告的结论必须与门禁一致——不能写"禁止执行删除"，
	// 但要如实提示 -force 放行，且仍引导人工确认（退出码 0、确认模板照常生成）。
	onlySampling := &PreflightResult{Table: "orders", Mode: ModeConditional, Items: []PreflightItem{
		{ID: PreflightIDPKShape, Title: "主键形态", Status: PreflightPass, Detail: "单列整型主键 id"},
		{ID: PreflightIDSampling, Title: "抽样", Status: PreflightFail, Detail: "抽样已关闭"},
		{ID: "", Title: ManualFreezeWrites.Title, Status: PreflightManual, Detail: ManualFreezeWrites.How},
	}}
	report := BuildPreflightReport(onlySampling, []ManualItem{ManualFreezeWrites}, "/tmp/confirm_orders.json")
	if strings.Contains(report, "禁止执行删除") {
		t.Fatalf("仅抽样关闭时报告不应写禁止执行删除（与门禁/退出码矛盾）:\n%s", report)
	}
	if !strings.Contains(report, "-force") {
		t.Fatalf("仅抽样关闭时报告应说明 -force 放行:\n%s", report)
	}
	if !strings.Contains(report, "confirm_orders.json") {
		t.Fatalf("仅抽样关闭时仍应给出人工确认文件指引:\n%s", report)
	}

	// 抽样关闭叠加硬否决：硬否决主导，必须禁止执行，且不引导签字。
	mixed := &PreflightResult{Table: "orders", Mode: ModeConditional, Items: []PreflightItem{
		{ID: PreflightIDSampling, Title: "抽样", Status: PreflightFail, Detail: "抽样已关闭"},
		{ID: PreflightIDInboundFK, Title: "入向外键", Status: PreflightFail, Detail: "级联外键"},
	}}
	bad := BuildPreflightReport(mixed, nil, "")
	if !strings.Contains(bad, "禁止执行删除") {
		t.Fatalf("存在硬否决项时报告必须禁止执行删除:\n%s", bad)
	}
	if strings.Contains(bad, "改为 true") {
		t.Fatal("存在硬否决项时不应引导人工签字放行")
	}
}

func TestHasProcessPrivilege(t *testing.T) {
	// 全局 PROCESS 或 ALL/ALL PRIVILEGES（ON *.*）算有权限。
	for _, g := range []string{
		"GRANT PROCESS ON *.* TO 'u'@'%'",
		"GRANT SELECT, PROCESS ON *.* TO 'u'@'%'",
		"GRANT ALL PRIVILEGES ON *.* TO 'u'@'%' WITH GRANT OPTION",
		"GRANT ALL ON *.* TO 'u'@'%'",
		"grant process on *.* to 'u'@'%'",
	} {
		if !HasProcessPrivilege([]string{g}) {
			t.Errorf("应识别出全局 PROCESS 权限: %s", g)
		}
	}
	// 库级/表级授权、仅 USAGE、角色名、空清单都算无权限，调用方须降级人工确认。
	for _, g := range []string{
		"GRANT PROCESS ON `db`.* TO 'u'@'%'",
		"GRANT SELECT ON db.t TO 'u'@'%'",
		"GRANT USAGE ON *.* TO 'u'@'%'",
		"GRANT 'readonly' TO 'u'@'%'",
		"",
	} {
		if HasProcessPrivilege([]string{g}) {
			t.Errorf("不应识别为有 PROCESS 权限: %s", g)
		}
	}
	if HasProcessPrivilege(nil) {
		t.Error("空权限清单不应判定为有 PROCESS 权限")
	}
	// 混合清单：任一行命中即算有权限（SHOW GRANTS 常有多行）。
	mixed := []string{
		"GRANT USAGE ON *.* TO 'u'@'%'",
		"GRANT SELECT ON `db`.* TO 'u'@'%'",
		"GRANT PROCESS ON *.* TO 'u'@'%'",
	}
	if !HasProcessPrivilege(mixed) {
		t.Error("多行清单中含全局 PROCESS 应判定为有权限")
	}
}

func TestWritePreflightReportFilenameUsesMillisecond(t *testing.T) {
	at := time.Date(2026, 11, 30, 20, 11, 52, 987654321, time.UTC)
	dir := t.TempDir()
	r := &PreflightResult{Table: "orders", Mode: ModeConditional}
	path, err := writePreflightReport(dir, r, nil, "", at)
	if err != nil {
		t.Fatalf("写预检报告失败: %v", err)
	}
	if got, want := filepath.Base(path), "preflight_orders_20261130_201152_987.md"; got != want {
		t.Fatalf("预检报告文件名应为 %q，实际 %q", want, got)
	}
}

// ============ 交互式人工签核 ============

func TestBuildPreflightConsoleGroupsAndSignMeaning(t *testing.T) {
	r := &PreflightResult{Table: "orders", Items: []PreflightItem{
		{ID: PreflightIDPKShape, Title: "主键形态", Status: PreflightPass, Detail: "单列整型主键 id"},
		{ID: PreflightIDInboundFK, Title: "入向外键", Status: PreflightManual, Detail: "限制型外键"},
	}}
	required := []ManualItem{ManualFreezeWrites, ManualConditionStable}
	console := BuildPreflightConsole(r, required)

	for _, want := range []string{
		"=== 表 orders 生产预检 ===",
		"【自动校验】", "[通过] 主键形态", "单列整型主键 id",
		"【需你确认】", "逐项回答 y/n", "共 2 项",
	} {
		if !strings.Contains(console, want) {
			t.Fatalf("终端展示应包含 %q，实际:\n%s", want, console)
		}
	}
	// 人工项不得在"自动校验"组重复出现：Manual 状态的项只在问答阶段展示。
	autoSection := console[strings.Index(console, "【自动校验】"):strings.Index(console, "【需你确认】")]
	if strings.Contains(autoSection, "入向外键") {
		t.Fatalf("人工确认项不应出现在自动校验组:\n%s", autoSection)
	}
	// 概要只报数量，禁止在此逐项展开——详情由 AskManualConfirmations 在问答时展示一次。
	for _, unwanted := range []string{
		"(1/2)", "(2/2)", ManualFreezeWrites.Title, ManualConditionStable.Title,
		ManualFreezeWrites.How, ManualFreezeWrites.Sign,
		ManualConditionStable.How, ManualConditionStable.Sign,
	} {
		if strings.Contains(console, unwanted) {
			t.Fatalf("概要中不应重复展示人工确认项 %q，实际:\n%s", unwanted, console)
		}
	}
}

func TestAllManualItemsHaveSignMeaning(t *testing.T) {
	for _, item := range manualItemByID {
		if strings.TrimSpace(item.Sign) == "" {
			t.Errorf("确认项 %s 缺少签核含义（答 y 表示什么），用户无法知道自己在签什么", item.ID)
		}
		if !strings.Contains(item.GuideText(), "答 y 表示：") {
			t.Errorf("确认项 %s 的 GuideText 未包含签核含义", item.ID)
		}
	}
}

func TestAskManualConfirmationsAllYes(t *testing.T) {
	required := []ManualItem{ManualFreezeWrites, ManualArchiveBackup}
	input := "y\nyes\n李四\n"
	var out bytes.Buffer
	answers, by, err := AskManualConfirmations(bufio.NewReader(strings.NewReader(input)), &out, required)
	if err != nil {
		t.Fatalf("全部答 y 应签核成功: %v", err)
	}
	if by != "李四" {
		t.Fatalf("确认人应为 李四，实际 %q", by)
	}
	for _, item := range required {
		if !answers[item.ID] {
			t.Errorf("项 %s 应为 true", item.ID)
		}
	}
	// 问答提示必须把"怎么核实"和"答 y 表示"都展示出来。
	for _, want := range []string{"请回答 [y/n]", ManualFreezeWrites.How, ManualFreezeWrites.Sign, "请输入确认人姓名"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("问答过程应输出 %q，实际:\n%s", want, out.String())
		}
	}
}

func TestAskManualConfirmationsRetryInvalidAnswer(t *testing.T) {
	required := []ManualItem{ManualFreezeWrites}
	input := "maybe\nY\n张三\n"
	var out bytes.Buffer
	_, by, err := AskManualConfirmations(bufio.NewReader(strings.NewReader(input)), &out, required)
	if err != nil {
		t.Fatalf("非法输入后重试应成功: %v", err)
	}
	if by != "张三" {
		t.Fatalf("确认人应为 张三，实际 %q", by)
	}
	if strings.Count(out.String(), "请输入 y 或 n。") != 1 {
		t.Fatalf("非法输入应提示一次并重试，实际输出:\n%s", out.String())
	}
}

func TestAskManualConfirmationsDeclined(t *testing.T) {
	required := []ManualItem{ManualFreezeWrites, ManualArchiveBackup}
	input := "y\nn\n" // 第二项答 n：不应再问确认人
	var out bytes.Buffer
	_, by, err := AskManualConfirmations(bufio.NewReader(strings.NewReader(input)), &out, required)
	if !errors.Is(err, ErrConfirmDeclined) {
		t.Fatalf("任一项答 n 应返回 ErrConfirmDeclined，实际 %v", err)
	}
	if by != "" {
		t.Fatalf("有项未确认时不应取得确认人，实际 %q", by)
	}
	if !strings.Contains(err.Error(), "归档表已完成备份") {
		t.Fatalf("拒绝信息应点名未确认项，实际 %v", err)
	}
	if strings.Contains(out.String(), "请输入确认人姓名") {
		t.Fatal("有项答 n 时不应询问确认人")
	}
}

func TestAskManualConfirmationsNoInput(t *testing.T) {
	var out bytes.Buffer
	_, _, err := AskManualConfirmations(bufio.NewReader(strings.NewReader("")), &out, []ManualItem{ManualFreezeWrites})
	if !errors.Is(err, ErrConfirmNoTerminal) {
		t.Fatalf("输入结束应返回 ErrConfirmNoTerminal，实际 %v", err)
	}
}

func TestWriteConfirmedConfirmationPassesGate(t *testing.T) {
	dir := t.TempDir()
	required := []ManualItem{ManualFreezeWrites, ManualArchiveBackup}
	fingerprint := "fp123"
	at := time.Date(2026, 12, 2, 14, 25, 30, 0, time.Local)
	path, err := WriteConfirmedConfirmation(dir, "orders", fingerprint, required, "张三", at)
	if err != nil {
		t.Fatalf("写签核文件失败: %v", err)
	}
	conf, err := LoadManualConfirmation(dir, "orders")
	if err != nil {
		t.Fatalf("读签核文件失败: %v", err)
	}
	if err := JudgeManualConfirmation(conf, fingerprint, required); err != nil {
		t.Fatalf("签核文件应通过门禁: %v", err)
	}
	if conf.ConfirmedBy != "张三" || conf.ConfirmedAt != "2026-12-02 14:25:30" {
		t.Fatalf("签核人/时间错误: %q / %q", conf.ConfirmedBy, conf.ConfirmedAt)
	}
	for _, item := range required {
		if !conf.Items[item.ID] {
			t.Errorf("项 %s 应为 true", item.ID)
		}
		if !strings.Contains(conf.Guide[item.ID], "答 y 表示：") {
			t.Errorf("项 %s 的 guide 应含签核含义", item.ID)
		}
	}
	if !strings.HasSuffix(path, "confirm_orders.json") {
		t.Fatalf("签核文件路径错误: %s", path)
	}
}

func TestArchiveConfirmationIfExists(t *testing.T) {
	dir := t.TempDir()
	if err := ArchiveConfirmationIfExists(dir, "orders", time.Now()); err != nil {
		t.Fatalf("无文件时应静默通过: %v", err)
	}
	if _, err := WriteConfirmedConfirmation(dir, "orders", "fp", []ManualItem{ManualFreezeWrites}, "李四", time.Now()); err != nil {
		t.Fatalf("写签核文件失败: %v", err)
	}
	if err := ArchiveConfirmationIfExists(dir, "orders", time.Date(2026, 12, 2, 14, 0, 0, 0, time.Local)); err != nil {
		t.Fatalf("留档失败: %v", err)
	}
	conf, err := LoadManualConfirmation(dir, "orders")
	if err != nil {
		t.Fatalf("读文件失败: %v", err)
	}
	if conf != nil {
		t.Fatal("留档后不应再有一份可放行的签核文件")
	}
	if _, err := os.Stat(filepath.Join(dir, "confirm_orders.json.20261202_140000")); err != nil {
		t.Fatalf("留档文件应存在: %v", err)
	}
}

func TestBuildPurgeCommandFromArgs(t *testing.T) {
	args := []string{"./db-migration-arm64", "-config", "config.yaml", "-action", "preflight", "-table", "orders"}
	got := BuildPurgeCommand(args, "trans_report_flow")
	want := "./db-migration-arm64 -config config.yaml -action purge -table trans_report_flow"
	if got != want {
		t.Fatalf("purge 命令应还原程序名与 config，实际 %q，期望 %q", got, want)
	}
	// 等号写法也要保留。
	args2 := []string{"./dbm", "-config=my.yaml", "-action", "preflight"}
	if got2 := BuildPurgeCommand(args2, "t"); got2 != "./dbm -config=my.yaml -action purge -table t" {
		t.Fatalf("等号形式的 config 未保留: %q", got2)
	}
}
