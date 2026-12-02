// 生产预检：把《生产执行检查清单》的一票否决条目落进工具。
//
// 设计原则（与清单一一对应）：
//   - 代码层能核对的事实（表结构、外键规则、触发器、索引、配置覆盖面、进度指纹）
//     自动查库判定，命中一票否决条目直接拒绝；
//   - 只有人能核实的业务事实（是否冻结写入、条件列是否稳定、磁盘容量、备份是否完成）
//     生成"人工确认清单"，要求确认文件逐项签字；
//   - purge 强制走本预检：一票否决项拒绝，人工确认项未确认时拒绝，且本门禁
//     不可用 -force 绕过（抽样关闭一项除外，仍按原有 -force 语义处理）。
//
// 结构与仓库其余部分一致：纯判定函数（JudgeXxx）便于单测，探测函数（probeXxx）只查库，
// 执行入口（RunPreflight / enforcePreflightGate）负责串流程。
package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ============ 结果结构 ============

// PreflightStatus 是单个核对项的三态结论。
type PreflightStatus string

const (
	PreflightPass   PreflightStatus = "通过"    // 代码层已核对，无需人工参与
	PreflightFail   PreflightStatus = "一票否决"  // 命中清单否决条目，禁止执行，不可绕过
	PreflightManual PreflightStatus = "需人工确认" // 工具查不了业务事实，必须人工核实后签字
)

// PreflightItem 是一项核对结果。
type PreflightItem struct {
	ID     string
	Title  string
	Status PreflightStatus
	Detail string
}

// PreflightResult 是一次预检的完整产出。
type PreflightResult struct {
	Table       string
	Mode        string
	Fingerprint string
	Items       []PreflightItem
}

// HardFailItems 返回不可绕过的一票否决项。
// 抽样关闭一项标为否决级，但走 purge 原有 -force 语义，不属于硬否决。
// 门禁判定、退出码、报告结论三处共用这一份口径，避免同一项在报告和工具里结论相反。
func (r *PreflightResult) HardFailItems() []PreflightItem {
	var out []PreflightItem
	for _, item := range r.Items {
		if item.Status == PreflightFail && item.ID != PreflightIDSampling {
			out = append(out, item)
		}
	}
	return out
}

// HasFail 是否存在不可绕过的一票否决项。
func (r *PreflightResult) HasFail() bool {
	return len(r.HardFailItems()) > 0
}

// hasSamplingFail 抽样是否被关掉（否决级提示，但按 -force 语义处理）。
func hasSamplingFail(r *PreflightResult) bool {
	for _, item := range r.Items {
		if item.ID == PreflightIDSampling && item.Status == PreflightFail {
			return true
		}
	}
	return false
}

// ManualItems 返回全部需人工确认的项。
func (r *PreflightResult) ManualItems() []PreflightItem {
	var out []PreflightItem
	for _, item := range r.Items {
		if item.Status == PreflightManual {
			out = append(out, item)
		}
	}
	return out
}

// ============ 核对项 ID ============

const (
	PreflightIDPKShape      = "pk_shape"               // 主键形态（单列整型）
	PreflightIDPKRange      = "pk_range"               // 主键 ≤0 或超 int64
	PreflightIDInboundFK    = "inbound_fk"             // 入向外键的删除规则
	PreflightIDDeleteTrig   = "delete_trigger"         // DELETE 触发器（条件模式）
	PreflightIDUniqueIdx    = "unique_index"           // 不含主键列的唯一索引
	PreflightIDNumericCover = "numeric_coverage"       // 数值列是否全部配置进 numeric_fields
	PreflightIDTolerance    = "tolerance"              // 容差合法性（负数/Inf/NaN）
	PreflightIDSampling     = "sampling"               // 抽样是否开启
	PreflightIDCheckpoint   = "checkpoint_fingerprint" // 进度文件指纹
	PreflightIDArchiveState = "archive_state"          // 归档表 / __new_empty 残留
	PreflightIDLongTrx      = "long_transactions"      // 长事务
	PreflightIDReplication  = "replication_lag"        // 主从延迟
	PreflightIDCapacity     = "disk_capacity"          // 磁盘容量
	PreflightIDGrants       = "account_grants"         // 账号权限
)

// ============ 人工确认项定义 ============

// ManualItem 是一项必须由人核实的检查。
//   - How 写清"怎么核实"，让人拿到清单就能照做；
//   - Sign 写清"答 y 表示你承诺了什么、答错会怎样"。没有这一项，签字人面对一串
//     false/true 不知道自己在签什么，工具把风险转嫁给别人却不给判断依据，是不可接受的。
type ManualItem struct {
	ID    string
	Title string
	How   string
	Sign  string
}

// GuideText 是某项人工确认的完整说明：怎么核实 + 答 y 的法律/数据后果。
// 报告、确认文件 guide、终端问答三处共用，避免口径不一致。
func (m ManualItem) GuideText() string {
	return m.Title + "：" + m.How + "\n答 y 表示：" + m.Sign
}

var (
	ManualFreezeWrites = ManualItem{
		ID:    "freeze_writes",
		Title: "源表已冻结写入",
		How:   "让业务停止对源表的写入（或整表只读），并核对监控确认冻结期间无新数据写入。purge 会删掉 migrate 之后源表上的新修改，这是硬前提。",
		Sign:  "你确认 purge 执行期间源表不会被写入。若冻结不实，migrate 之后产生的新修改会被删除，归档表里没有这些新数据，删除后无法恢复。",
	}
	ManualConditionStable = ManualItem{
		ID:    "condition_columns_stable",
		Title: "条件列不会被业务更新",
		How:   "逐列确认 condition 里用到的列不是业务会 UPDATE 的列。条件列被更新会让已搬运/已删除的行集合漂移，两侧校验永久对不上。",
		Sign:  "你确认 condition 涉及的列在搬运和删除期间不会被 UPDATE。若被更新，命中行集合会漂移，可能出现该搬的没搬、不该删的被删，且两侧校验会永久对不上。",
	}
	ManualRestrictedFK = ManualItem{
		ID:    "restricted_fk_coordinated",
		Title: "RESTRICT 外键已与业务/DBA 协调",
		How:   "删除会被这些外键拦住导致批次中断。确认业务与 DBA 知情，或临时禁用相关约束的方案已评审。",
		Sign:  "你确认这些外键的拦截作用已被业务与 DBA 知情接受，purge 遇到拦截会停下并交人工处置，届时由你协调，不会为跑通而强删子表数据。",
	}
	ManualDeleteTrigger = ManualItem{
		ID:    "delete_trigger_evaluated",
		Title: "DELETE 触发器已评估并接受",
		How:   "purge 的删除会触发这些触发器，产生额外的写入或连带删除。确认触发器逻辑与业务影响已评估并接受。",
		Sign:  "你确认触发器随 purge 删除产生的额外写入或连带删除已在评估范围内，且这些副作用会在删除时真实发生，不是只存在于测试环境。",
	}
	ManualUniqueIndexes = ManualItem{
		ID:    "unique_indexes_evaluated",
		Title: "不含主键列的唯一索引已评估",
		How:   "确认这些唯一列在搬运期间不会被改值、也不会删除后复用（否则 ON DUPLICATE KEY UPDATE 会整行改写归档表另一行，行数校验发现不了）。清单禁止为跑通而加 -force 硬跑此项。",
		Sign:  "你确认这些唯一列在搬运期间不会改值或复用。若判断错误，归档表会被整行改写且行数校验发现不了，等于用错误数据通过校验；此项不能用 -force 代替核实。",
	}
	ManualNumericColumns = ManualItem{
		ID:    "numeric_columns_confirmed",
		Title: "未配置的数值列不含金额/数量语义",
		How:   "逐列确认报告中列出的未配置数值列不是金额或数量列（如状态码、计数字段）。若是，请补进 verify.numeric_fields 后重新搬运校验（该配置参与指纹）。",
		Sign:  "你确认这些数值列不承载金额或数量语义、不需要参与校验。若判断错误，这些列的值不一致不会被数值校验发现，删除后无法追回。",
	}
	ManualArchiveTable = ManualItem{
		ID:    "archive_table_confirmed",
		Title: "已存在的归档表来源已确认",
		How:   "归档表里已有数据但没有进度文件：确认它是此前同配置任务的归档表，而不是别的任务残留。确认不了就先人工核对表内容。",
		Sign:  "你确认归档表里的现有数据属于本任务此前同配置的归档，而非其他任务残留。若认错来源，校验会基于错误数据得出错误结论，可能把不该删的数据删掉。",
	}
	ManualLongTrx = ManualItem{
		ID:    "long_trx_confirmed",
		Title: "长事务影响已确认",
		How:   "存在长时间运行的事务（或无法查询事务列表）。确认它们不涉及本表，或等其结束后再执行。",
		Sign:  "你确认这些长事务不涉及本表、或已结束。若涉及本表且仍在运行，会让比对结果不稳定或删除长时间卡住，未查清就签字等于放行一个自己没验证的前提。",
	}
	ManualReplication = ManualItem{
		ID:    "replication_lag_confirmed",
		Title: "主从延迟已确认",
		How:   "从库延迟超过阈值（或无法查询复制状态）。确认延迟可控或已调小 batch_size 延后执行。",
		Sign:  "你确认当前从库延迟可接受、或已调小 batch_size 延后执行。若延迟未查清，删除期间主从状态不一致，出问题时的恢复依据可能不可用。",
	}
	ManualCapacity = ManualItem{
		ID:    "disk_capacity_confirmed",
		Title: "磁盘剩余空间充足",
		How:   "确认目标库所在主机磁盘剩余空间 ≥ 源表数据+索引大小的 1.2 倍（报告中给出了实测表大小，剩余空间需在主机上核实）。",
		Sign:  "你确认目标主机剩余空间足以容纳归档数据。若空间不足，搬运或校验会在中途失败，留下半截数据，且此时源表未被删除，需要你清理后重跑。",
	}
	ManualGrants = ManualItem{
		ID:    "account_grants_confirmed",
		Title: "账号权限满足最小权限",
		How:   "对照报告中 SHOW GRANTS 输出：条件模式需 SELECT/DELETE 源表、CREATE 库、SELECT/INSERT/UPDATE/DELETE 归档表；过大权限（如整库 DROP）先收紧。",
		Sign:  "你确认所用账号权限既够用又不越权。权限不足会让删除中途失败；权限过大（如整库 DROP）则在本任务之外留下误操作风险，二者都由签字人负责。",
	}
	ManualArchiveBackup = ManualItem{
		ID:    "archive_backup_done",
		Title: "归档表已完成备份",
		How:   "mysqldump 导出归档表，确认文件非空且可解析。这是 purge 前最后一道保险，删除后源表数据只能从这里恢复。",
		Sign:  "你确认归档表已导出为非空且可解析的备份。这是删除后唯一的数据恢复来源；若备份实际不可用，删掉的源表数据将永久丢失。",
	}
)

// manualItemByID 按 ID 取确认项定义，报告与确认文件共用这一份文案。
var manualItemByID = map[string]ManualItem{
	ManualFreezeWrites.ID:    ManualFreezeWrites,
	ManualConditionStable.ID: ManualConditionStable,
	ManualRestrictedFK.ID:    ManualRestrictedFK,
	ManualDeleteTrigger.ID:   ManualDeleteTrigger,
	ManualUniqueIndexes.ID:   ManualUniqueIndexes,
	ManualNumericColumns.ID:  ManualNumericColumns,
	ManualArchiveTable.ID:    ManualArchiveTable,
	ManualLongTrx.ID:         ManualLongTrx,
	ManualReplication.ID:     ManualReplication,
	ManualCapacity.ID:        ManualCapacity,
	ManualGrants.ID:          ManualGrants,
	ManualArchiveBackup.ID:   ManualArchiveBackup,
}

// ============ 纯判定函数 ============

// FKRule 是一条"别人引用本表"的外键及其删除规则。
type FKRule struct {
	ChildTable     string
	ConstraintName string
	DeleteRule     string
}

// JudgeInboundFKRules 判定入向外键的删除规则（清单一票否决第 2 条）。
//   - CASCADE / SET NULL：purge 删源表行时数据库会静默删改子表数据，一票否决；
//   - RESTRICT / NO ACTION：删除会被拦住导致批次中断，不丢数据但必须先协调，人工确认。
func JudgeInboundFKRules(rules []FKRule) (PreflightStatus, string, string) {
	if len(rules) == 0 {
		return PreflightPass, "无入向外键引用本表", ""
	}
	var hard, soft []string
	for _, r := range rules {
		label := fmt.Sprintf("%s.%s（删除规则 %s）", r.ChildTable, r.ConstraintName, r.DeleteRule)
		switch strings.ToUpper(r.DeleteRule) {
		case "CASCADE", "SET NULL":
			hard = append(hard, label)
		default: // RESTRICT / NO ACTION / 其他未知值一律按需协调处理
			soft = append(soft, label)
		}
	}
	if len(hard) > 0 {
		return PreflightFail,
			"存在级联外键，purge 删除源表行时数据库会静默删改子表数据：\n  - " + strings.Join(hard, "\n  - "), ""
	}
	return PreflightManual,
		"存在限制型外键，删除会被拦住导致批次中断：\n  - " + strings.Join(soft, "\n  - "),
		ManualRestrictedFK.ID
}

// TriggerInfo 是源表上的一条触发器。
type TriggerInfo struct {
	Name   string
	Timing string
	Event  string
}

// JudgeDeleteTriggers 判定源表触发器（清单一票否决第 3 条，条件模式）。
// 只有 DELETE 事件的触发器会在 purge 删除时触发；INSERT/UPDATE 触发器不受删除影响，如实提示即可。
func JudgeDeleteTriggers(trigs []TriggerInfo) (PreflightStatus, string, string) {
	var del, other []string
	for _, tr := range trigs {
		label := fmt.Sprintf("%s（%s %s）", tr.Name, tr.Timing, tr.Event)
		if strings.EqualFold(tr.Event, "DELETE") {
			del = append(del, label)
		} else {
			other = append(other, label)
		}
	}
	if len(del) > 0 {
		return PreflightManual,
			"存在 DELETE 触发器，purge 的删除会触发它们产生额外写入：\n  - " + strings.Join(del, "\n  - "),
			ManualDeleteTrigger.ID
	}
	if len(other) > 0 {
		return PreflightPass, "无 DELETE 触发器（INSERT/UPDATE 触发器不受删除影响：" + strings.Join(other, "、") + "）", ""
	}
	return PreflightPass, "无触发器", ""
}

// JudgeNumericCoverage 判定数值列是否全部配置进 verify.numeric_fields（清单第 6 条）。
// 工具分不清哪列是金额、哪列是状态码，所以未覆盖时不直接否决，而是列出清单交人工逐列确认。
// 列名按配置校验同款精确匹配（buildReviewFields 也是精确匹配），口径一致。
func JudgeNumericCoverage(numericCols, configured []string) (PreflightStatus, string, string) {
	if len(numericCols) == 0 {
		return PreflightPass, "表中没有数值类型的列", ""
	}
	set := make(map[string]bool, len(configured))
	for _, name := range configured {
		set[name] = true
	}
	var missing []string
	for _, col := range numericCols {
		if !set[col] {
			missing = append(missing, col)
		}
	}
	if len(missing) == 0 {
		return PreflightPass, fmt.Sprintf("全部 %d 个数值列都已配置进 verify.numeric_fields", len(numericCols)), ""
	}
	return PreflightManual,
		fmt.Sprintf("以下 %d 个数值列未配置进 verify.numeric_fields：%s。这些列不做求和/最值/非空数校验，只剩抽样兜底。",
			len(missing), strings.Join(missing, ", ")),
		ManualNumericColumns.ID
}

// JudgeCheckpointFingerprint 判定进度文件指纹（清单第 11 条）。
func JudgeCheckpointFingerprint(cp *Checkpoint, fingerprint string) (PreflightStatus, string) {
	if cp == nil {
		return PreflightPass, "尚无进度文件（首次执行）"
	}
	if cp.Fingerprint != fingerprint {
		return PreflightFail,
			fmt.Sprintf("进度文件指纹 %s 与当前配置 %s 不一致（清单第 11 条），不得手改进度掩盖", cp.Fingerprint, fingerprint)
	}
	return PreflightPass, fmt.Sprintf("进度指纹一致（阶段 %s，已搬运 %d 行）", cp.Stage, cp.RowsDone)
}

// ============ SQL 构建 ============

// int64MaxSQL 是 int64 的上限。工具游标与主键扫描都用 int64 承载，超过即溢出。
const int64MaxSQL = "9223372036854775807"

// BuildKeyOverflowCheckQuery 生成"主键是否超出 int64 范围"的检查 SQL（清单第 4 条）。
// 无符号 bigint 的值可以超过 int64 上限，扫描时会溢出报错；有符号主键时该查询恒为 0，代价可忽略。
func BuildKeyOverflowCheckQuery(table, condition, keyCol string) string {
	where := fmt.Sprintf("%s > %s", qIdent(keyCol), int64MaxSQL)
	if condition != "" {
		where = "(" + condition + ") AND " + where
	}
	return fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE %s", qIdent(table), where)
}

// ============ 探测函数（只查库，不做判定） ============

// probeInboundFKRules 查询引用本表的外键及其删除规则。
func probeInboundFKRules(ctx context.Context, db *sql.DB, table string) ([]FKRule, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT rc.TABLE_NAME, rc.CONSTRAINT_NAME, rc.DELETE_RULE
		FROM information_schema.REFERENTIAL_CONSTRAINTS rc
		WHERE rc.CONSTRAINT_SCHEMA = DATABASE() AND rc.REFERENCED_TABLE_NAME = ?
		ORDER BY rc.TABLE_NAME, rc.CONSTRAINT_NAME`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FKRule
	for rows.Next() {
		var r FKRule
		if err := rows.Scan(&r.ChildTable, &r.ConstraintName, &r.DeleteRule); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// probeTableTriggerDetails 查询源表上的触发器（含事件类型，供区分 DELETE 触发器）。
func probeTableTriggerDetails(ctx context.Context, db *sql.DB, table string) ([]TriggerInfo, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT TRIGGER_NAME, ACTION_TIMING, EVENT_MANIPULATION
		FROM information_schema.TRIGGERS
		WHERE EVENT_OBJECT_SCHEMA = DATABASE() AND EVENT_OBJECT_TABLE = ?
		ORDER BY TRIGGER_NAME`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TriggerInfo
	for rows.Next() {
		var t TriggerInfo
		if err := rows.Scan(&t.Name, &t.Timing, &t.Event); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// probeTableSize 读取源表的数据与索引字节数（information_schema 估算值，用于容量确认）。
func probeTableSize(ctx context.Context, db *sql.DB, table string) (dataBytes, indexBytes int64, err error) {
	var d, i sql.NullInt64
	err = db.QueryRowContext(ctx, `
		SELECT DATA_LENGTH, INDEX_LENGTH FROM information_schema.TABLES
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ?`, table).Scan(&d, &i)
	if err != nil {
		return 0, 0, err
	}
	return d.Int64, i.Int64, nil
}

// longTrxSecondsThreshold 是"长事务"的秒数阈值（清单 1.8/1.7：长事务与 RENAME、行锁互相拖累）。
const longTrxSecondsThreshold = 300

// LongTrxInfo 是一条运行中的事务。
type LongTrxInfo struct {
	ThreadID int64
	Seconds  int64
	Query    string
}

// probeLongTransactions 查询当前运行中的事务。
// 注意：无 PROCESS 权限时本查询通常不报错，只返回当前账号自己的事务；
// 因此"查得到且列表为空"并不等于"没有长事务"。调用方必须先用 HasProcessPrivilege 校验权限。
func probeLongTransactions(ctx context.Context, db *sql.DB) ([]LongTrxInfo, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT trx_mysql_thread_id, TIMESTAMPDIFF(SECOND, trx_started, NOW()), IFNULL(trx_query, '')
		FROM information_schema.INNODB_TRX
		ORDER BY trx_started`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LongTrxInfo
	for rows.Next() {
		var t LongTrxInfo
		if err := rows.Scan(&t.ThreadID, &t.Seconds, &t.Query); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// probeReplicationLag 查询从库延迟秒数。
// 返回 isReplica=false 表示本机不是副本（单实例，直接通过）。
// 老版本 MySQL 没有 SHOW REPLICA STATUS，退回 SHOW SLAVE STATUS；都失败时返回错误，由调用方降级。
func probeReplicationLag(ctx context.Context, db *sql.DB) (isReplica bool, lag sql.NullInt64, err error) {
	rows, err := db.QueryContext(ctx, "SHOW REPLICA STATUS")
	if err != nil {
		rows, err = db.QueryContext(ctx, "SHOW SLAVE STATUS")
		if err != nil {
			return false, sql.NullInt64{}, err
		}
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return false, sql.NullInt64{}, err
	}
	idx := -1
	for i, c := range cols {
		if strings.EqualFold(c, "Seconds_Behind_Source") || strings.EqualFold(c, "Seconds_Behind_Master") {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false, sql.NullInt64{}, fmt.Errorf("复制状态里找不到延迟列（Seconds_Behind_Source / Seconds_Behind_Master）")
	}
	if !rows.Next() {
		if e := rows.Err(); e != nil {
			return false, sql.NullInt64{}, e
		}
		return false, sql.NullInt64{}, nil // 不是副本
	}
	vals := make([]interface{}, len(cols))
	scanners := make([]interface{}, len(cols))
	for i := range vals {
		scanners[i] = &vals[i]
	}
	if err := rows.Scan(scanners...); err != nil {
		return false, sql.NullInt64{}, err
	}
	return true, nullInt64FromAny(vals[idx]), nil
}

// nullInt64FromAny 把 database/sql 扫出来的原始值转成 NullInt64（驱动可能给 int64 或 []byte）。
func nullInt64FromAny(v interface{}) sql.NullInt64 {
	switch x := v.(type) {
	case int64:
		return sql.NullInt64{Int64: x, Valid: true}
	case []byte:
		n, e := strconv.ParseInt(string(x), 10, 64)
		if e != nil {
			return sql.NullInt64{}
		}
		return sql.NullInt64{Int64: n, Valid: true}
	default:
		return sql.NullInt64{}
	}
}

// probeGrants 读取当前账号的权限清单。读不了时返回错误，由调用方降级为人工确认。
func probeGrants(ctx context.Context, db *sql.DB) ([]string, error) {
	rows, err := db.QueryContext(ctx, "SHOW GRANTS FOR CURRENT_USER()")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var g string
		if err := rows.Scan(&g); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// HasProcessPrivilege 从 SHOW GRANTS FOR CURRENT_USER() 的输出判断当前账号是否持有
// 全局 PROCESS 权限——这是查询 information_schema.INNODB_TRX 全部事务的前提。
// 只有 ON *.* 的授权才算；库级/表级授权不可能包含 PROCESS。
//
// 保守原则：MySQL 8.0 经角色继承的权限可能不展开在 CURRENT_USER() 输出里。
// 识别不到时返回 false，调用方据此降级为人工确认——宁可多核实一次，
// 也不能把"只看得到自己事务的空列表"误判成"当前没有长事务"而静默放行。
func HasProcessPrivilege(grants []string) bool {
	for _, g := range grants {
		upper := strings.ToUpper(g)
		on := strings.Index(upper, " ON ")
		to := strings.Index(upper, " TO ")
		if on < 0 || to < on || !strings.HasPrefix(upper, "GRANT ") {
			continue
		}
		// 全局授权范围：ON *.*（兼容反引号写法）。
		scope := strings.TrimSpace(upper[on+len(" ON ") : to])
		scope = strings.ReplaceAll(scope, "`", "")
		if scope != "*.*" {
			continue
		}
		// 权限列表：GRANT 之后、ON 之前，按逗号切分逐项比对。
		privs := strings.TrimSpace(upper[len("GRANT "):on])
		for _, p := range strings.Split(privs, ",") {
			switch strings.TrimSpace(p) {
			case "PROCESS", "ALL", "ALL PRIVILEGES":
				return true
			}
		}
	}
	return false
}

// ============ 预检主流程（条件模式） ============

// RunPreflight 对条件模式跑完整的清单核对。
// 返回 result（含全部核对项）、required（本次必须人工确认的项）、error（预检自身执行失败，与"发现否决项"不同）。
func RunPreflight(ctx context.Context, db *sql.DB, cfg *Config, t *TableCfg) (*PreflightResult, []ManualItem, error) {
	fingerprint := ConfigFingerprint(*t)
	result := &PreflightResult{Table: t.Name, Mode: t.Mode, Fingerprint: fingerprint}
	var required []ManualItem

	add := func(id, title string, status PreflightStatus, detail string, manualID string) {
		result.Items = append(result.Items, PreflightItem{ID: id, Title: title, Status: status, Detail: detail})
		if manualID != "" {
			required = append(required, manualItemByID[manualID])
		}
	}

	// 1. 主键形态 + 取值范围（清单第 4 条）。
	pk, pkErr := probePrimaryKey(ctx, db, t.Name)
	var keyCol string
	if pkErr == nil {
		keyCol, pkErr = judgePrimaryKeyUsable(t.KeyColumn, pk)
	}
	if pkErr != nil {
		add(PreflightIDPKShape, "主键形态", PreflightFail, pkErr.Error(), "")
		keyCol = ""
	} else {
		add(PreflightIDPKShape, "主键形态", PreflightPass,
			fmt.Sprintf("单列整型主键 %s（%s）", pk.Column, pk.DataType), "")
		// 非正主键：工具游标从 0 开始，≤0 的行永远搬不到也删不到， migrate 已拒绝，这里再核一次。
		nonPositive, err := hasNonPositiveKey(ctx, db, t.Name, t.Condition, keyCol)
		if err != nil {
			return nil, nil, fmt.Errorf("预检主键范围失败: %w", err)
		}
		if nonPositive {
			add(PreflightIDPKRange, "主键取值范围", PreflightFail,
				"存在主键 ≤0 的命中行（游标从 0 开始，这些行永远无法搬运，且此拒绝不可 -force）", "")
		}
		var overflow int64
		if err := db.QueryRowContext(ctx, BuildKeyOverflowCheckQuery(t.Name, t.Condition, keyCol)).Scan(&overflow); err != nil {
			return nil, nil, fmt.Errorf("预检主键溢出失败: %w", err)
		}
		if overflow > 0 {
			add(PreflightIDPKRange, "主键取值范围", PreflightFail,
				fmt.Sprintf("存在 %d 行主键超过 int64 上限，扫描会溢出", overflow), "")
		}
		if !nonPositive && overflow == 0 {
			add(PreflightIDPKRange, "主键取值范围", PreflightPass, "无 ≤0 或超 int64 上限的命中行", "")
		}
	}

	// 2. 入向外键（清单第 2 条）。
	fkRules, err := probeInboundFKRules(ctx, db, t.Name)
	if err != nil {
		return nil, nil, fmt.Errorf("预检入向外键失败: %w", err)
	}
	status, detail, manualID := JudgeInboundFKRules(fkRules)
	add(PreflightIDInboundFK, "入向外键删除规则", status, detail, manualID)

	// 3. DELETE 触发器（清单第 3 条，条件模式）。
	trigs, err := probeTableTriggerDetails(ctx, db, t.Name)
	if err != nil {
		return nil, nil, fmt.Errorf("预检触发器失败: %w", err)
	}
	status, detail, manualID = JudgeDeleteTriggers(trigs)
	add(PreflightIDDeleteTrig, "DELETE 触发器", status, detail, manualID)

	// 4. 不含主键列的唯一索引（清单第 5 条）。
	idxs, err := tableIndexes(ctx, db, t.Name)
	if err != nil {
		return nil, nil, fmt.Errorf("预检索引失败: %w", err)
	}
	conflicts := upsertConflictIndexes(idxs, keyCol)
	if len(conflicts) == 0 {
		add(PreflightIDUniqueIdx, "唯一索引", PreflightPass, "所有唯一索引都包含主键列", "")
	} else {
		var names []string
		for _, idx := range conflicts {
			names = append(names, fmt.Sprintf("%s（%s）", idx.Name, strings.Join(idx.Columns, ", ")))
		}
		add(PreflightIDUniqueIdx, "唯一索引", PreflightManual,
			"存在不含主键列的唯一索引："+strings.Join(names, "、"), ManualUniqueIndexes.ID)
	}

	// 5. 数值列覆盖（清单第 6 条）。
	cols, err := tableColumns(ctx, db, t.Name)
	if err != nil {
		return nil, nil, fmt.Errorf("预检列信息失败: %w", err)
	}
	var numericCols []string
	for _, c := range cols {
		if NumericKindFromDBType(c.DataType) != NumericNone {
			numericCols = append(numericCols, c.Name)
		}
	}
	status, detail, manualID = JudgeNumericCoverage(numericCols, t.Verify.NumericFields)
	add(PreflightIDNumericCover, "数值列覆盖", status, detail, manualID)

	// 6. 容差（清单第 7 条）：LoadConfig 已拒绝负数/Inf/NaN，这里报告实测值供人工对照业务精度。
	tols := t.Verify.Tolerances()
	add(PreflightIDTolerance, "容差", PreflightPass,
		fmt.Sprintf("FLOAT 容差 abs=%v rel=%v，DOUBLE 容差 abs=%v rel=%v（合法性已由配置校验保证，数值是否匹配业务精度请人工核对）",
			tols.Float.Abs, tols.Float.Rel, tols.Double.Abs, tols.Double.Rel), "")

	// 7. 抽样（清单第 8 条）。该项的 -force 放行走 purge 原有语义，预检只如实报告。
	if t.Verify.SampleEnabled() {
		add(PreflightIDSampling, "抽样", PreflightPass,
			fmt.Sprintf("已开启（%d 轮 × 每轮 %d 行）", t.Verify.Rounds(), t.Verify.PerRound()), "")
	} else {
		add(PreflightIDSampling, "抽样", PreflightFail,
			"抽样已关闭（清单第 8 条）。抽样是发现两行数据互换的唯一手段；若明确接受漏检风险，删除时需 -force（会记入审计）", "")
	}

	// 8. 进度文件指纹（清单第 11 条）。
	cp, err := LoadCheckpoint(cfg.Checkpoint.Dir, t.Name)
	if err != nil {
		return nil, nil, err
	}
	status, detail = JudgeCheckpointFingerprint(cp, fingerprint)
	add(PreflightIDCheckpoint, "进度文件指纹", status, detail, "")

	// 9. 归档表 / 临时空表残留（清单第 12 条相关项）。
	archiveExists, err := tableExists(ctx, db, t.ArchiveTable)
	if err != nil {
		return nil, nil, fmt.Errorf("预检归档表失败: %w", err)
	}
	if archiveExists {
		archiveRows, err := countRows(ctx, db, t.ArchiveTable, "")
		if err != nil {
			return nil, nil, fmt.Errorf("预检归档表行数失败: %w", err)
		}
		if cp == nil && archiveRows > 0 {
			add(PreflightIDArchiveState, "归档表状态", PreflightManual,
				fmt.Sprintf("归档表 %s 已存在且有 %d 行数据，但没有进度文件：来源不明，需人工确认", t.ArchiveTable, archiveRows),
				ManualArchiveTable.ID)
		} else {
			add(PreflightIDArchiveState, "归档表状态", PreflightPass,
				fmt.Sprintf("归档表已存在，共 %d 行（配合进度文件续跑）", archiveRows), "")
		}
	} else {
		add(PreflightIDArchiveState, "归档表状态", PreflightFail,
			fmt.Sprintf("归档表 %s 不存在：数据尚未搬运，必须先执行 migrate，不能直接删除", t.ArchiveTable), "")
	}
	emptyTable := t.Name + "__new_empty"
	emptyExists, err := tableExists(ctx, db, emptyTable)
	if err != nil {
		return nil, nil, fmt.Errorf("预检临时空表失败: %w", err)
	}
	if emptyExists {
		add(PreflightIDArchiveState, "临时空表", PreflightFail,
			fmt.Sprintf("临时空表 %s 残留，请先清理", emptyTable), "")
	}

	// 10. 长事务（清单 1.7）：INNODB_TRX 对无 PROCESS 权限的账号不报错，只返回本账号自己的事务，
	//     空列表不能当成"没有长事务"。先用权限清单确认能看全部事务，看不了就降级人工确认。
	grants, grantsErr := probeGrants(ctx, db)
	switch {
	case grantsErr != nil:
		add(PreflightIDLongTrx, "长事务", PreflightManual,
			"无法读取账号权限（"+grantsErr.Error()+"），不能确认能否查询全部事务；请人工执行 information_schema.INNODB_TRX 核对", ManualLongTrx.ID)
	case !HasProcessPrivilege(grants):
		add(PreflightIDLongTrx, "长事务", PreflightManual,
			"当前账号无全局 PROCESS 权限：information_schema.INNODB_TRX 只返回本账号自己的事务，无法据此判断有无其他长事务；请人工查询核对", ManualLongTrx.ID)
	default:
		trxList, err := probeLongTransactions(ctx, db)
		if err != nil {
			add(PreflightIDLongTrx, "长事务", PreflightManual,
				"无法查询事务列表（"+err.Error()+"），请人工执行 information_schema.INNODB_TRX 查询核对", ManualLongTrx.ID)
		} else {
			var long []string
			for _, trx := range trxList {
				if trx.Seconds > longTrxSecondsThreshold {
					q := trx.Query
					if len(q) > 80 {
						q = q[:80] + "…"
					}
					long = append(long, fmt.Sprintf("线程 %d 已运行 %d 秒（%s）", trx.ThreadID, trx.Seconds, q))
				}
			}
			if len(long) > 0 {
				add(PreflightIDLongTrx, "长事务", PreflightManual,
					fmt.Sprintf("存在超过 %d 秒的长事务：\n  - %s", longTrxSecondsThreshold, strings.Join(long, "\n  - ")), ManualLongTrx.ID)
			} else {
				add(PreflightIDLongTrx, "长事务", PreflightPass,
					fmt.Sprintf("已确认可查询全部事务；当前 %d 个事务均不超过 %d 秒", len(trxList), longTrxSecondsThreshold), "")
			}
		}
	}

	// 11. 主从延迟（清单 1.8）：阈值 10 秒，超标或查不了转人工。
	isReplica, lag, err := probeReplicationLag(ctx, db)
	switch {
	case err != nil:
		add(PreflightIDReplication, "主从延迟", PreflightManual,
			"无法查询复制状态（"+err.Error()+"），请人工执行 SHOW REPLICA STATUS 核对", ManualReplication.ID)
	case !isReplica:
		add(PreflightIDReplication, "主从延迟", PreflightPass, "本实例未配置主从复制", "")
	case !lag.Valid:
		add(PreflightIDReplication, "主从延迟", PreflightManual,
			"延迟值不可用（Seconds_Behind_Source 为 NULL），请人工核对复制状态", ManualReplication.ID)
	case lag.Int64 > 10:
		add(PreflightIDReplication, "主从延迟", PreflightManual,
			fmt.Sprintf("从库延迟 %d 秒（超过 10 秒），请调小 batch_size 或延后执行", lag.Int64), ManualReplication.ID)
	default:
		add(PreflightIDReplication, "主从延迟", PreflightPass, fmt.Sprintf("从库延迟 %d 秒", lag.Int64), "")
	}

	// 12. 容量：表大小可实测，磁盘剩余只能在主机上核实，恒为人工确认项（清单 1.7）。
	dataBytes, idxBytes, err := probeTableSize(ctx, db, t.Name)
	if err != nil {
		return nil, nil, fmt.Errorf("预检表大小失败: %w", err)
	}
	add(PreflightIDCapacity, "磁盘容量", PreflightManual,
		fmt.Sprintf("源表数据 %.1f MB + 索引 %.1f MB，建议磁盘剩余 ≥ %.1f MB（1.2 倍），请在主机上核实",
			float64(dataBytes)/1024/1024, float64(idxBytes)/1024/1024, float64(dataBytes+idxBytes)*1.2/1024/1024),
		ManualCapacity.ID)

	// 13. 账号权限（清单 2.6）：复用第 10 条已读取的权限清单，不重复查库。
	if grantsErr != nil {
		add(PreflightIDGrants, "账号权限", PreflightManual,
			"无法读取权限（"+grantsErr.Error()+"），请人工执行 SHOW GRANTS FOR CURRENT_USER() 核对", ManualGrants.ID)
	} else {
		add(PreflightIDGrants, "账号权限", PreflightManual,
			"当前账号权限：\n  - "+strings.Join(grants, "\n  - ")+"\n请对照清单核对是否满足最小权限", ManualGrants.ID)
	}

	// 14. 只有人能核实的固定项：冻结写入、条件列稳定、归档表备份。
	add("", ManualFreezeWrites.Title, PreflightManual, ManualFreezeWrites.How, ManualFreezeWrites.ID)
	add("", ManualConditionStable.Title, PreflightManual, ManualConditionStable.How, ManualConditionStable.ID)
	add("", ManualArchiveBackup.Title, PreflightManual, ManualArchiveBackup.How, ManualArchiveBackup.ID)

	return result, required, nil
}

// ============ 报告生成 ============

// BuildPreflightReport 生成给人看的预检报告（写文件 + 控制台共用）。
func BuildPreflightReport(r *PreflightResult, required []ManualItem, confirmPath string) string {
	var sb strings.Builder
	sb.WriteString("# 生产预检报告\n")
	sb.WriteString(fmt.Sprintf("- 表: %s（模式 %s）\n", r.Table, r.Mode))
	sb.WriteString(fmt.Sprintf("- 配置指纹: %s\n", r.Fingerprint))
	sb.WriteString(fmt.Sprintf("- 生成时间: %s\n", time.Now().Format("2006-01-02 15:04:05")))
	sb.WriteString("\n## 核对结果\n\n")
	for _, item := range r.Items {
		sb.WriteString(fmt.Sprintf("【%s】%s：%s\n", item.Status, item.Title, item.Detail))
	}
	pass, fail, manual := 0, 0, 0
	for _, item := range r.Items {
		switch item.Status {
		case PreflightPass:
			pass++
		case PreflightFail:
			fail++
		case PreflightManual:
			manual++
		}
	}
	sb.WriteString(fmt.Sprintf("\n## 小结：通过 %d 项，一票否决 %d 项，需人工确认 %d 项\n", pass, fail, manual))
	// 结论口径必须与门禁（HasFail / enforcePreflightGate）一致：
	// 抽样关闭是一票否决级提示，但走 -force 语义，不构成"禁止执行删除"的硬否决。
	if r.HasFail() {
		sb.WriteString("\n存在不可绕过的一票否决项，禁止执行删除；逐项处置后再跑一次预检。\n")
		return sb.String()
	}
	if samplingFail := hasSamplingFail(r); samplingFail {
		sb.WriteString("\n抽样已关闭（一票否决级提示，可 -force 放行，会记入审计）：删除默认被拒，需显式加 -force。\n")
	}
	if manual > 0 {
		sb.WriteString("\n## 需人工确认的项\n\n")
		sb.WriteString("这些项在 preflight 时逐项问答确认，本报告仅作存档。确认文件由工具自动写入，无需手工编辑：\n")
		sb.WriteString(confirmPath + "\n\n")
		for _, item := range required {
			sb.WriteString(fmt.Sprintf("### %s：%s\n%s\n\n", item.ID, item.Title, item.GuideText()))
		}
		sb.WriteString("全部确认后即可执行 purge；确认文件指纹与配置绑定，改配置需重新确认。\n")
	} else {
		sb.WriteString("\n无需人工确认项，可直接执行后续动作。\n")
	}
	return sb.String()
}

// writePreflightReport 把报告写入输出目录（毫秒时间戳避免同秒覆盖）。at 由调用方传入，便于测试精确断言。
func writePreflightReport(outputDir string, r *PreflightResult, required []ManualItem, confirmPath string, at time.Time) (string, error) {
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return "", fmt.Errorf("创建输出目录失败: %w", err)
	}
	name := fmt.Sprintf("preflight_%s_%s.md", safeFileComponent(r.Table), fileStamp(at))
	path := filepath.Join(outputDir, name)
	content := BuildPreflightReport(r, required, confirmPath)
	if err := os.WriteFile(path, []byte(content), reportFileMode); err != nil {
		return "", fmt.Errorf("写预检报告失败: %w", err)
	}
	return path, nil
}

// ============ 人工确认文件 ============

// ManualConfirmation 是人工确认文件的内容。Items 的 key 是 ManualItem.ID，true 表示人工已核实。
// 指纹绑定当前配置：改配置后确认结果作废，必须重新确认。
type ManualConfirmation struct {
	Table       string            `json:"table"`
	Fingerprint string            `json:"fingerprint"`
	ConfirmedBy string            `json:"confirmed_by"` // 确认人，必填，不能匿名放行
	ConfirmedAt string            `json:"confirmed_at"`
	Items       map[string]bool   `json:"items"`
	Guide       map[string]string `json:"guide"` // id → 事项说明，仅供填写者参考，不参与判定
}

func manualConfirmPath(dir, table string) string {
	return filepath.Join(dir, fmt.Sprintf("confirm_%s.json", safeFileComponent(table)))
}

// LoadManualConfirmation 读取确认文件；不存在返回 nil, nil。
func LoadManualConfirmation(dir, table string) (*ManualConfirmation, error) {
	data, err := os.ReadFile(manualConfirmPath(dir, table))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("读取人工确认文件失败: %w", err)
	}
	var conf ManualConfirmation
	if err := json.Unmarshal(data, &conf); err != nil {
		return nil, fmt.Errorf("解析人工确认文件失败: %w", err)
	}
	return &conf, nil
}

// JudgeManualConfirmation 校验确认文件是否覆盖本次预检的全部人工项。
// 纯函数，四个拒绝分支都有独立文案：缺文件、指纹不符、匿名、有未确认项。
func JudgeManualConfirmation(conf *ManualConfirmation, fingerprint string, required []ManualItem) error {
	if conf == nil {
		return fmt.Errorf("人工确认文件不存在（需确认 %d 项）", len(required))
	}
	if conf.Fingerprint != fingerprint {
		return fmt.Errorf("人工确认文件指纹 %s 与当前配置指纹 %s 不一致，确认结果不能沿用，请重新确认", conf.Fingerprint, fingerprint)
	}
	if strings.TrimSpace(conf.ConfirmedBy) == "" {
		return fmt.Errorf("人工确认文件缺少 confirmed_by（确认人），不能匿名放行")
	}
	// 确认时间同样是签核的一部分：留空或随手写的字符串不能构成有效签字。
	// 兼容两种填写习惯：带时区的 2026-11-30T10:00:00+08:00 和不带时区的 2026-11-30 10:00:00。
	if strings.TrimSpace(conf.ConfirmedAt) == "" {
		return fmt.Errorf("人工确认文件缺少 confirmed_at（确认时间），不能放行")
	}
	value := strings.TrimSpace(conf.ConfirmedAt)
	timeOK := false
	for _, layout := range []string{time.RFC3339, "2006-01-02 15:04:05"} {
		if _, err := time.Parse(layout, value); err == nil {
			timeOK = true
			break
		}
	}
	if !timeOK {
		return fmt.Errorf("人工确认文件的 confirmed_at（确认时间）格式不合法: %q；请写成 2026-11-30 10:00:00 或 2026-11-30T10:00:00+08:00", conf.ConfirmedAt)
	}
	var missing []ManualItem
	for _, item := range required {
		if !conf.Items[item.ID] {
			missing = append(missing, item)
		}
	}
	if len(missing) > 0 {
		var sb strings.Builder
		sb.WriteString(fmt.Sprintf("还有 %d 项未人工确认：", len(missing)))
		for _, item := range missing {
			sb.WriteString(fmt.Sprintf("\n  - %s：%s", item.Title, item.How))
		}
		return fmt.Errorf("%s", sb.String())
	}
	return nil
}

// maxConfirmItems 是人工确认文件允许的最大条目数。
// 清单里的确认项是固定集合（十余项），超限说明文件被异常写入，拒绝继续合并以免失控。
const maxConfirmItems = 200

// ConfirmTimePlaceholder 是确认文件模板里 confirmed_at 的占位文本。
// 故意不是合法时间格式：人工若只勾选确认项、填了确认人却漏填签核时间，
// 门禁会明确拒绝，避免把"模板生成时间"误当作"实际签核时间"通过审计。
const ConfirmTimePlaceholder = "请填写实际签核时间"

// WriteConfirmTemplate 生成（或更新）确认文件。
//   - 指纹一致且文件已存在：**合并**本次预检新增的确认项，保留人工已填写的
//     确认值、确认人与时间。不合并的话，preflight 之后数据库状态变化（如 purge 时
//     恰好出现长事务）会让门禁要求一个文件里没有的新项，而文件永远补不进去，
//     只能手工编辑 JSON，流程就卡死了；
//   - 指纹不一致：旧文件留档改名（带旧指纹），再写新模板。
func WriteConfirmTemplate(dir, table, fingerprint string, required []ManualItem) (string, error) {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", fmt.Errorf("创建确认目录失败: %w", err)
	}
	path := manualConfirmPath(dir, table)
	if data, err := os.ReadFile(path); err == nil {
		var existing ManualConfirmation
		if jsonErr := json.Unmarshal(data, &existing); jsonErr != nil {
			// 损坏文件若被静默重写，人工已填的签字会无声丢失。宁可拒绝并要求人工处置。
			return "", fmt.Errorf("已有人工确认文件 %s 不是合法 JSON（%v），拒绝覆盖以免丢失人工签字；请人工核对并处置该文件后重新执行 preflight", path, jsonErr)
		}
		if existing.Fingerprint == fingerprint {
			return mergeConfirmItems(path, existing, required)
		}
		archived := path + "." + existing.Fingerprint
		if err := os.Rename(path, archived); err != nil {
			return "", fmt.Errorf("留档旧确认文件失败: %w", err)
		}
		fmt.Printf("配置已变更，旧人工确认文件已留档为 %s，需重新确认。\n", archived)
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("读取旧确认文件失败: %w", err)
	}
	if len(required) > maxConfirmItems {
		return "", fmt.Errorf("本次预检需人工确认 %d 项，超过确认文件条目上限 %d，拒绝生成模板", len(required), maxConfirmItems)
	}
	conf := ManualConfirmation{
		Table:       table,
		Fingerprint: fingerprint,
		// 预填不可直接通过的占位文本，而不是模板生成时间。
		// 人工必须显式填写实际签核时间，否则格式校验会拒绝放行。
		ConfirmedAt: ConfirmTimePlaceholder,
		Items:       make(map[string]bool, len(required)),
		Guide:       make(map[string]string, len(required)),
	}
	for _, item := range required {
		conf.Items[item.ID] = false
		conf.Guide[item.ID] = item.GuideText()
	}
	data, err := json.MarshalIndent(conf, "", "  ")
	if err != nil {
		return "", fmt.Errorf("序列化确认模板失败: %w", err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		return "", fmt.Errorf("写确认模板失败: %w", err)
	}
	return path, nil
}

// mergeConfirmItems 把本次预检新增的确认项并入已有确认文件，已有的确认值与确认人原样保留。
// 没有新增项时不重写文件，避免无意义的mtime变化。
func mergeConfirmItems(path string, existing ManualConfirmation, required []ManualItem) (string, error) {
	if existing.Items == nil {
		existing.Items = make(map[string]bool, len(required))
	}
	if existing.Guide == nil {
		existing.Guide = make(map[string]string, len(required))
	}
	changed := false
	for _, item := range required {
		if _, ok := existing.Items[item.ID]; !ok {
			if len(existing.Items) >= maxConfirmItems {
				return "", fmt.Errorf("确认文件 %s 已有 %d 条（上限 %d），拒绝继续合并新项；"+
					"请人工清理已不再适用的条目后重试", path, len(existing.Items), maxConfirmItems)
			}
			existing.Items[item.ID] = false
			existing.Guide[item.ID] = item.GuideText()
			changed = true
		}
	}
	if !changed {
		return path, nil
	}
	data, err := json.MarshalIndent(existing, "", "  ")
	if err != nil {
		return "", fmt.Errorf("序列化确认文件失败: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return "", fmt.Errorf("写确认文件失败: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return "", fmt.Errorf("提交确认文件失败: %w", err)
	}
	return path, nil
}

// ============ purge 门禁与动作入口 ============

// enforcePreflightGate 是 purge 的删除前门禁：
//   - 一票否决项 → 拒绝（抽样关闭一项除外，由调用方按原有 -force 语义处理）；
//   - 人工确认项 → 校验确认文件（指纹绑定 + 逐项 true + 确认人），未齐备即拒绝；
//   - 本门禁不可用 -force 绕过。
func enforcePreflightGate(ctx context.Context, db *sql.DB, cfg *Config, t *TableCfg, fingerprint string) error {
	result, required, err := RunPreflight(ctx, db, cfg, t)
	if err != nil {
		return fmt.Errorf("生产预检执行失败: %w", err)
	}
	fails := result.HardFailItems()
	if len(fails) > 0 {
		var sb strings.Builder
		sb.WriteString("生产预检发现一票否决项，禁止删除（本门禁不可用 -force 绕过）：")
		for _, item := range fails {
			sb.WriteString(fmt.Sprintf("\n  - 【%s】%s", item.Title, item.Detail))
		}
		sb.WriteString("\n处置后执行 -action preflight 复查。源表未做任何改动。")
		return fmt.Errorf("%s", sb.String())
	}
	conf, err := LoadManualConfirmation(cfg.Checkpoint.Dir, t.Name)
	if err != nil {
		return err
	}
	if err := JudgeManualConfirmation(conf, fingerprint, required); err != nil {
		var sb strings.Builder
		sb.WriteString(fmt.Sprintf("人工确认未完成，禁止删除: %v\n", err))
		sb.WriteString(fmt.Sprintf("确认文件: %s\n", manualConfirmPath(cfg.Checkpoint.Dir, t.Name)))
		sb.WriteString("请在终端执行 -action preflight -table " + t.Name + "，逐项核实后回答 y/n 完成签核（签核文件由工具自动写入，无需手工编辑）；")
		sb.WriteString("本门禁不可用 -force 绕过。")
		return fmt.Errorf("%s", sb.String())
	}
	fmt.Printf("表 %s 生产预检通过：自动核对 %d 项（无否决），人工确认 %d 项已确认。\n",
		t.Name, len(result.Items), len(required))
	return nil
}

// ============ 交互式人工签核 ============

// BuildPreflightConsole 把预检结果按"自动校验 / 需你确认"两组逐项展示。
// 纯函数，便于单测断言分组标题与每一项的签核含义都出现在终端输出里。
func BuildPreflightConsole(r *PreflightResult, required []ManualItem) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "=== 表 %s 生产预检 ===\n", r.Table)
	sb.WriteString("【自动校验】以下由工具核对，无需你参与：\n")
	for _, item := range r.Items {
		// 人工项在 result.Items 里也以 PreflightManual 存在，但它在"需你确认"组逐项问答，
		// 这里重复列一遍会让人误以为还要为它做额外动作。
		if item.Status == PreflightManual {
			continue
		}
		fmt.Fprintf(&sb, "  [%s] %s：%s\n", item.Status, item.Title, item.Detail)
	}
	if len(required) == 0 {
		sb.WriteString("【需你确认】本次无需人工确认项。\n")
		return sb.String()
	}
	fmt.Fprintf(&sb, "\n【需你确认】逐项核实，逐项回答 y/n（共 %d 项）\n", len(required))
	for i, item := range required {
		fmt.Fprintf(&sb, "\n(%d/%d) %s\n", i+1, len(required), item.Title)
		fmt.Fprintf(&sb, "      怎么核实：%s\n", item.How)
		fmt.Fprintf(&sb, "      答 y 表示：%s\n", item.Sign)
	}
	return sb.String()
}

// ErrConfirmDeclined 表示有人工确认项未答 y，签核未完成。
var ErrConfirmDeclined = fmt.Errorf("有人工确认项未答 y")

// ErrConfirmNoTerminal 表示标准输入不是交互式终端，不能做签核问答。
var ErrConfirmNoTerminal = fmt.Errorf("交互式签核需要终端输入")

// AskManualConfirmations 逐项问答收集签核：每项答 y/n，答完所有项再问确认人。
// in/out 由调用方注入，函数本身不碰全局 stdin，便于用 strings.Reader 单测。
// 任一项答 n 返回 ErrConfirmDeclined，不询问确认人，也不产生任何可放行的签核结果。
func AskManualConfirmations(in *bufio.Reader, out io.Writer, required []ManualItem) (map[string]bool, string, error) {
	answers := make(map[string]bool, len(required))
	var declined []string
	for i, item := range required {
		fmt.Fprintf(out, "\n(%d/%d) %s\n", i+1, len(required), item.Title)
		fmt.Fprintf(out, "      怎么核实：%s\n", item.How)
		fmt.Fprintf(out, "      答 y 表示：%s\n", item.Sign)
	readAnswer:
		for {
			fmt.Fprint(out, "      请回答 [y/n]: ")
			line, err := in.ReadString('\n')
			if err == io.EOF {
				return nil, "", fmt.Errorf("%w: 标准输入已结束（第 %d 项未答），源表未做任何改动", ErrConfirmNoTerminal, i+1)
			}
			if err != nil {
				return nil, "", fmt.Errorf("读取第 %d 项输入失败: %w", i+1, err)
			}
			switch strings.ToLower(strings.TrimSpace(line)) {
			case "y", "yes":
				answers[item.ID] = true
				break readAnswer
			case "n", "no":
				answers[item.ID] = false
				declined = append(declined, item.Title)
				break readAnswer
			default:
				fmt.Fprintln(out, "      请输入 y 或 n。")
			}
		}
	}
	if len(declined) > 0 {
		var sb strings.Builder
		sb.WriteString(fmt.Sprintf("以下 %d 项未确认，本次签核未完成，源表未做任何改动：", len(declined)))
		for _, title := range declined {
			sb.WriteString("\n  - " + title)
		}
		sb.WriteString("\n请逐项核实后重新执行 -action preflight。")
		return answers, "", fmt.Errorf("%w: %s", ErrConfirmDeclined, sb.String())
	}
	fmt.Fprint(out, "\n请输入确认人姓名（写入签核记录）: ")
	line, err := in.ReadString('\n')
	if err == io.EOF {
		return nil, "", fmt.Errorf("%w: 标准输入已结束（未填写确认人），源表未做任何改动", ErrConfirmNoTerminal)
	}
	if err != nil {
		return nil, "", fmt.Errorf("读取确认人失败: %w", err)
	}
	by := strings.TrimSpace(line)
	if by == "" {
		return answers, "", fmt.Errorf("确认人姓名不能为空，本次签核未完成，源表未做任何改动")
	}
	return answers, by, nil
}

// WriteConfirmedConfirmation 原子写入"全部已确认"的签核文件。
// 只由交互式签核调用；时间取实际签核时刻，不用占位符，避免把模板生成时间误当签字时间。
func WriteConfirmedConfirmation(dir, table, fingerprint string, required []ManualItem, confirmedBy string, at time.Time) (string, error) {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", fmt.Errorf("创建确认目录失败: %w", err)
	}
	conf := ManualConfirmation{
		Table:       table,
		Fingerprint: fingerprint,
		ConfirmedBy: confirmedBy,
		ConfirmedAt: at.Format("2006-01-02 15:04:05"),
		Items:       make(map[string]bool, len(required)),
		Guide:       make(map[string]string, len(required)),
	}
	for _, item := range required {
		conf.Items[item.ID] = true
		conf.Guide[item.ID] = item.GuideText()
	}
	data, err := json.MarshalIndent(conf, "", "  ")
	if err != nil {
		return "", fmt.Errorf("序列化签核文件失败: %w", err)
	}
	path := manualConfirmPath(dir, table)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return "", fmt.Errorf("写签核临时文件失败: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return "", fmt.Errorf("提交签核文件失败: %w", err)
	}
	return path, nil
}

// ArchiveConfirmationIfExists 把已有签核文件改名留档，确保本次未签核成功时
// 不会有一份旧签核被 purge 误当作有效签字放行。
func ArchiveConfirmationIfExists(dir, table string, at time.Time) error {
	path := manualConfirmPath(dir, table)
	if _, err := os.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("检查已有签核文件失败: %w", err)
	}
	archived := path + "." + at.Format("20060102_150405")
	if err := os.Rename(path, archived); err != nil {
		return fmt.Errorf("留档已有签核文件失败: %w", err)
	}
	fmt.Printf("已有签核文件已留档为 %s，本次需重新逐项签核。\n", archived)
	return nil
}

// StdinIsTerminal 判断标准输入是否为交互式终端（字符设备）。
func StdinIsTerminal() bool {
	info, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) != 0
}

// BuildPurgeCommand 用当前命令行还原完整 purge 命令：程序名与 -config 原样保留，
// 只替换 -action 并补 -table，避免硬编码可执行文件名和配置路径。
func BuildPurgeCommand(args []string, table string) string {
	parts := []string{"dbmigration-lite"}
	if len(args) > 0 {
		parts[0] = args[0]
	}
	for i := 1; i < len(args); i++ {
		a := args[i]
		if a == "-config" || a == "--config" {
			if i+1 < len(args) {
				parts = append(parts, a, args[i+1])
				i++
			}
			continue
		}
		if strings.HasPrefix(a, "-config=") || strings.HasPrefix(a, "--config=") {
			parts = append(parts, a)
		}
	}
	parts = append(parts, "-action", "purge", "-table", table)
	return strings.Join(parts, " ")
}

// RunPreflightAction 执行 preflight 动作：跑核对、逐项展示、出报告。
// 存在一票否决项时返回错误（退出码非 0），需人工确认时在终端逐项问答，
// 全部确认才写入签核文件；任一项未答 y 则不留可放行文件并返回错误。
func RunPreflightAction(ctx context.Context, db *sql.DB, cfg *Config, t *TableCfg) error {
	result, required, err := RunPreflight(ctx, db, cfg, t)
	if err != nil {
		return err
	}
	confirmPath := manualConfirmPath(cfg.Checkpoint.Dir, t.Name)
	if result.HasFail() {
		// 有否决项时不生成签核文件：先把事实问题处置掉，否则旧签核会成为无效放行的诱饵。
		reportPath, err := writePreflightReport(cfg.Output.Dir, result, nil, confirmPath, time.Now())
		if err != nil {
			return err
		}
		fmt.Printf("生产预检未通过（存在一票否决项），报告已保存到: %s\n", reportPath)
		return fmt.Errorf("表 %s 生产预检存在一票否决项，处置后请重新执行 -action preflight", t.Name)
	}

	fmt.Print(BuildPreflightConsole(result, required))

	if len(required) == 0 {
		reportPath, err := writePreflightReport(cfg.Output.Dir, result, nil, confirmPath, time.Now())
		if err != nil {
			return err
		}
		fmt.Printf("\n表 %s 预检全部通过，无需人工确认；报告已保存到: %s\n", t.Name, reportPath)
		return nil
	}

	if !StdinIsTerminal() {
		return fmt.Errorf("%w: 表 %s 有 %d 项需人工确认，请在终端执行 -action preflight -table %s 逐项签核；报告与确认项已在上文列出",
			ErrConfirmNoTerminal, t.Name, len(required), t.Name)
	}

	answers, by, err := AskManualConfirmations(bufio.NewReader(os.Stdin), os.Stdout, required)
	if err != nil {
		// 签核未完成：留档旧签核，避免 purge 误用上一次的签字放行。
		if archiveErr := ArchiveConfirmationIfExists(cfg.Checkpoint.Dir, t.Name, time.Now()); archiveErr != nil {
			return fmt.Errorf("签核未完成（%v），且留档旧签核文件失败: %w", err, archiveErr)
		}
		return err
	}
	// 防御：纯函数保证全 y 才返回 by，这里再核一次，避免未来改动放出带 false 的签核。
	for _, item := range required {
		if !answers[item.ID] {
			return fmt.Errorf("表 %s 签核结果异常：项 %s 未确认，拒绝写入签核文件，源表未做任何改动", t.Name, item.ID)
		}
	}

	now := time.Now()
	if err := ArchiveConfirmationIfExists(cfg.Checkpoint.Dir, t.Name, now); err != nil {
		return err
	}
	confirmWritten, err := WriteConfirmedConfirmation(cfg.Checkpoint.Dir, t.Name, result.Fingerprint, required, by, now)
	if err != nil {
		return err
	}
	reportPath, err := writePreflightReport(cfg.Output.Dir, result, required, confirmWritten, now)
	if err != nil {
		return err
	}
	fmt.Printf("\n已写入签核文件: %s\n", confirmWritten)
	fmt.Printf("确认人: %s  签核时间: %s\n", by, now.Format("2006-01-02 15:04:05"))
	fmt.Printf("报告已存档: %s（仅存档，无需修改）\n", reportPath)
	fmt.Printf("源表未做任何改动。删除命令: %s\n", BuildPurgeCommand(os.Args, t.Name))
	return nil
}

// RunPreflightFullTableAction 是全表模式的预检：只做只读报告，不强制确认文件。
// 全表模式是原子改名，不走删除逻辑；依赖问题由 migrate 直接拒绝，
// 改名副作用（触发器/外键定义/自增计数器不会跟到新表）由 migrate 的 -force 语义处置。
func RunPreflightFullTableAction(ctx context.Context, db *sql.DB, cfg *Config, t *TableCfg) error {
	fingerprint := ConfigFingerprint(*t)
	result := &PreflightResult{Table: t.Name, Mode: t.Mode, Fingerprint: fingerprint}

	// 归档表与临时空表（清单第 12 条）。
	archiveExists, err := tableExists(ctx, db, t.ArchiveTable)
	if err != nil {
		return fmt.Errorf("预检归档表失败: %w", err)
	}
	if archiveExists {
		result.Items = append(result.Items, PreflightItem{ID: PreflightIDArchiveState, Title: "归档表状态",
			Status: PreflightFail, Detail: fmt.Sprintf("归档表 %s 已存在，改名会覆盖既有数据（清单第 12 条），请先人工处置旧表", t.ArchiveTable)})
	} else {
		result.Items = append(result.Items, PreflightItem{ID: PreflightIDArchiveState, Title: "归档表状态",
			Status: PreflightPass, Detail: "归档表不存在，全新搬运"})
	}
	emptyTable := t.Name + "__new_empty"
	emptyExists, err := tableExists(ctx, db, emptyTable)
	if err != nil {
		return fmt.Errorf("预检临时空表失败: %w", err)
	}
	if emptyExists {
		result.Items = append(result.Items, PreflightItem{ID: PreflightIDArchiveState, Title: "临时空表",
			Status: PreflightFail, Detail: fmt.Sprintf("临时空表 %s 残留，请先清理", emptyTable)})
	}

	// 别人引用本表（外键/视图）：改名会牵连，migrate 会直接拒绝，预检提前给结论。
	deps, err := probeDependencies(ctx, db, t.Name)
	if err != nil {
		return fmt.Errorf("预检依赖失败: %w", err)
	}
	if err := judgeDependenciesAllowed(deps); err != nil {
		result.Items = append(result.Items, PreflightItem{ID: PreflightIDInboundFK, Title: "外部依赖",
			Status: PreflightFail, Detail: err.Error()})
	} else {
		result.Items = append(result.Items, PreflightItem{ID: PreflightIDInboundFK, Title: "外部依赖",
			Status: PreflightPass, Detail: "无视图引用、无入向外键"})
	}

	// 改名副作用：对象不会跟到新表，需人工评估后用 migrate 的 -force 明确承担。
	triggers, err := probeTableTriggers(ctx, db, t.Name)
	if err != nil {
		return fmt.Errorf("预检触发器失败: %w", err)
	}
	outFKs, err := probeOutboundForeignKeys(ctx, db, t.Name)
	if err != nil {
		return fmt.Errorf("预检外键失败: %w", err)
	}
	autoIncCols, err := probeAutoIncrementColumns(ctx, db, t.Name)
	if err != nil {
		return fmt.Errorf("预检自增列失败: %w", err)
	}
	// 自增值对齐会在 migrate 时按实际主键处理，预检从保守角度把全部自增列列为副作用。
	sideErr := judgeRenameSideEffects(triggers, outFKs, autoIncCols, "")
	if sideErr != nil {
		result.Items = append(result.Items, PreflightItem{ID: "rename_side_effects", Title: "改名副作用",
			Status: PreflightManual, Detail: sideErr.Error() + "\n评估并接受后，执行 migrate 时加 -force（会记入审计）。"})
	} else {
		result.Items = append(result.Items, PreflightItem{ID: "rename_side_effects", Title: "改名副作用",
			Status: PreflightPass, Detail: "无触发器/外键/非主键自增列，改名无副作用"})
	}

	reportPath, err := writePreflightReport(cfg.Output.Dir, result, nil, "", time.Now())
	if err != nil {
		return err
	}
	fmt.Println(BuildPreflightReport(result, nil, ""))
	fmt.Printf("生产预检报告已保存到: %s\n", reportPath)
	if result.HasFail() {
		return fmt.Errorf("表 %s 生产预检存在一票否决项，处置后请重新执行 -action preflight", t.Name)
	}
	if len(result.ManualItems()) > 0 {
		fmt.Printf("表 %s 存在需人工确认的项，评估后按报告指引执行 migrate。\n", t.Name)
	}
	return nil
}
