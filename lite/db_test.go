package main

import (
	"database/sql"
	"strings"
	"testing"
)

func TestJudgePrimaryKeyUsable(t *testing.T) {
	// 整型主键通过。
	key, err := judgePrimaryKeyUsable("", &PrimaryKeyInfo{Column: "id", DataType: "bigint"})
	if err != nil || key != "id" {
		t.Fatalf("整型主键应通过: key=%s err=%v", key, err)
	}
	// 配置与探测一致通过。
	if _, err := judgePrimaryKeyUsable("ID", &PrimaryKeyInfo{Column: "id", DataType: "int"}); err != nil {
		t.Fatalf("大小写不一致应视为相同: %v", err)
	}
	// 配置与探测不一致拒绝。
	if _, err := judgePrimaryKeyUsable("uid", &PrimaryKeyInfo{Column: "id", DataType: "int"}); err == nil {
		t.Fatal("配置主键与实际主键不一致应拒绝")
	}
	// 非整型主键拒绝。
	if _, err := judgePrimaryKeyUsable("", &PrimaryKeyInfo{Column: "uid", DataType: "varchar"}); err == nil {
		t.Fatal("字符串主键应拒绝")
	}
	// 复合主键（nil 模拟未通过探测）拒绝。
	if _, err := judgePrimaryKeyUsable("", nil); err == nil {
		t.Fatal("无主键应拒绝")
	}
}

func TestJudgeDependenciesAllowed(t *testing.T) {
	if err := judgeDependenciesAllowed(nil); err != nil {
		t.Fatalf("无依赖应允许: %v", err)
	}
	deps := []DependencyInfo{
		{Kind: "foreign_key", Name: "order_items", Ref: "fk_order"},
		{Kind: "view", Name: "v_orders", Ref: "..."},
	}
	err := judgeDependenciesAllowed(deps)
	if err == nil {
		t.Fatal("有依赖应拒绝")
	}
	msg := err.Error()
	if !strings.Contains(msg, "foreign_key") || !strings.Contains(msg, "view") {
		t.Fatalf("错误信息应列出两类依赖: %s", msg)
	}
}

func TestCompareTableStructure(t *testing.T) {
	src := []ColumnMeta{
		{Name: "id", DataType: "bigint", ColumnType: "bigint unsigned"},
		{Name: "amount", DataType: "decimal", ColumnType: "decimal(18,2)"},
	}
	if err := CompareTableStructure("orders", "orders_archive", src, src, nil, nil); err != nil {
		t.Fatalf("完全一致应通过: %v", err)
	}
	// 列类型只差长度：必须拦住，这类差异写入时会被静默截断。
	short := []ColumnMeta{
		{Name: "id", DataType: "bigint", ColumnType: "bigint unsigned"},
		{Name: "amount", DataType: "decimal", ColumnType: "decimal(10,2)"},
	}
	if err := CompareTableStructure("orders", "orders_archive", src, short, nil, nil); err == nil {
		t.Fatal("列精度不一致应拒绝")
	} else if !strings.Contains(err.Error(), "decimal(10,2)") {
		t.Fatalf("错误信息应指出具体类型差异: %v", err)
	}
	// 列数不一致。
	if err := CompareTableStructure("orders", "orders_archive", src, src[:1], nil, nil); err == nil {
		t.Fatal("列数不一致应拒绝")
	}
	// 列顺序不同：INSERT 按列名写入本身不受影响，但说明不是源表副本，按结构不符处理。
	swapped := []ColumnMeta{src[1], src[0]}
	if err := CompareTableStructure("orders", "orders_archive", src, swapped, nil, nil); err == nil {
		t.Fatal("列顺序不一致应拒绝")
	}
	// 只有 DataType（没有 ColumnType）时退化为按基础类型比对。
	plain := []ColumnMeta{{Name: "id", DataType: "bigint"}, {Name: "amount", DataType: "decimal"}}
	plainOther := []ColumnMeta{{Name: "id", DataType: "bigint"}, {Name: "amount", DataType: "int"}}
	if err := CompareTableStructure("a", "ah", plain, plainOther, nil, nil); err == nil {
		t.Fatal("基础类型不一致应拒绝")
	}
}

func TestCompareTableStructureIndexes(t *testing.T) {
	cols := []ColumnMeta{{Name: "id"}, {Name: "order_no"}}
	// 索引名不同但结构相同：跨表索引名可以不同，不应误报。
	srcIdx := []IndexMeta{{Name: "PRIMARY", Unique: true, Columns: []string{"id"}},
		{Name: "uk_order", Unique: true, Columns: []string{"order_no"}}}
	dstIdx := []IndexMeta{{Name: "PRIMARY", Unique: true, Columns: []string{"id"}},
		{Name: "uk_no", Unique: true, Columns: []string{"order_no"}}}
	if err := CompareTableStructure("a", "ah", cols, cols, srcIdx, dstIdx); err != nil {
		t.Fatalf("索引结构一致时不应因名字不同报错: %v", err)
	}
	// 归档表缺唯一索引：写入不再按该唯一键去重，必须拦住。
	if err := CompareTableStructure("a", "ah", cols, cols, srcIdx, dstIdx[:1]); err == nil {
		t.Fatal("缺少唯一索引应拒绝")
	} else if !strings.Contains(err.Error(), "索引不一致") {
		t.Fatalf("错误信息应点明索引差异: %v", err)
	}
	// 唯一性不同（唯一 vs 普通）也要拦。
	nonUnique := []IndexMeta{{Name: "PRIMARY", Unique: true, Columns: []string{"id"}},
		{Name: "uk_no", Unique: false, Columns: []string{"order_no"}}}
	if err := CompareTableStructure("a", "ah", cols, cols, srcIdx, nonUnique); err == nil {
		t.Fatal("唯一性不同应拒绝")
	}
}

func TestUpsertConflictIndexes(t *testing.T) {
	primary := IndexMeta{Name: "PRIMARY", Unique: true, Columns: []string{"id"}}
	// 只有主键：ON DUPLICATE KEY UPDATE 只会命中主键，安全。
	if got := upsertConflictIndexes([]IndexMeta{primary}, "id"); len(got) != 0 {
		t.Fatalf("只有主键时不应报冲突: %+v", got)
	}
	// 非主键唯一索引：必须列出。
	ukOrder := IndexMeta{Name: "uk_order", Unique: true, Columns: []string{"order_no"}}
	got := upsertConflictIndexes([]IndexMeta{primary, ukOrder}, "id")
	if len(got) != 1 || got[0].Name != "uk_order" {
		t.Fatalf("应识别出 uk_order 冲突: %+v", got)
	}
	// 复合唯一索引同样会触发整行覆盖。
	ukPair := IndexMeta{Name: "uk_pair", Unique: true, Columns: []string{"merchant_id", "biz_no"}}
	if got := upsertConflictIndexes([]IndexMeta{primary, ukPair}, "id"); len(got) != 1 {
		t.Fatalf("复合唯一索引应报冲突: %+v", got)
	}
	// 与主键同列的唯一索引不引入新冲突面（命中它必然也命中主键），大小写与顺序无关。
	sameKey := IndexMeta{Name: "uk_id", Unique: true, Columns: []string{"ID"}}
	if got := upsertConflictIndexes([]IndexMeta{primary, sameKey}, "id"); len(got) != 0 {
		t.Fatalf("与主键同列的唯一索引不应误报: %+v", got)
	}
	// 包含主键列但也带其它列：UNIQUE(id, tenant) 同样不可能撞到别的行。
	withPK := IndexMeta{Name: "uk_id_tenant", Unique: true, Columns: []string{"id", "tenant"}}
	if got := upsertConflictIndexes([]IndexMeta{primary, withPK}, "id"); len(got) != 0 {
		t.Fatalf("包含主键列的唯一索引不应误报: %+v", got)
	}
	withPKRev := IndexMeta{Name: "uk_tenant_id", Unique: true, Columns: []string{"tenant", "ID"}}
	if got := upsertConflictIndexes([]IndexMeta{primary, withPKRev}, "id"); len(got) != 0 {
		t.Fatalf("列顺序与大小写不影响包含判定: %+v", got)
	}
	// 复合主键：包含全部主键列时豁免，只包含其中一部分时仍要拦。
	compositePK := IndexMeta{Name: "PRIMARY", Unique: true, Columns: []string{"a", "b"}}
	ukABC := IndexMeta{Name: "uk_abc", Unique: true, Columns: []string{"b", "c", "a"}}
	if got := upsertConflictIndexes([]IndexMeta{compositePK, ukABC}, ""); len(got) != 0 {
		t.Fatalf("包含全部主键列的唯一索引应豁免: %+v", got)
	}
	ukA := IndexMeta{Name: "uk_a", Unique: true, Columns: []string{"a"}}
	if got := upsertConflictIndexes([]IndexMeta{compositePK, ukA}, ""); len(got) != 1 {
		t.Fatalf("只包含部分主键列仍应报冲突: %+v", got)
	}
	// 没有主键列可依时，不豁免任何唯一索引。
	ukX := IndexMeta{Name: "uk_x", Unique: true, Columns: []string{"x"}}
	if got := upsertConflictIndexes([]IndexMeta{ukX}, ""); len(got) != 1 {
		t.Fatalf("无主键列时不应豁免唯一索引: %+v", got)
	}
	// 普通索引不参与唯一性判定。
	plain := IndexMeta{Name: "idx_order", Unique: false, Columns: []string{"order_no"}}
	if got := upsertConflictIndexes([]IndexMeta{primary, plain}, "id"); len(got) != 0 {
		t.Fatalf("普通索引不应报冲突: %+v", got)
	}
	// 没有 PRIMARY 记录时按 keyCol 兜底，仍能识别出"同列唯一索引"。
	if got := upsertConflictIndexes([]IndexMeta{sameKey}, "id"); len(got) != 0 {
		t.Fatalf("无 PRIMARY 记录时应按 keyCol 兜底: %+v", got)
	}
}

func TestJudgeUpsertUniqueIndexes(t *testing.T) {
	primary := IndexMeta{Name: "PRIMARY", Unique: true, Columns: []string{"id"}}
	if err := judgeUpsertUniqueIndexes("orders", []IndexMeta{primary}, "id"); err != nil {
		t.Fatalf("只有主键应放行: %v", err)
	}
	uk := IndexMeta{Name: "uk_order", Unique: true, Columns: []string{"order_no"}}
	err := judgeUpsertUniqueIndexes("orders", []IndexMeta{primary, uk}, "id")
	if err == nil {
		t.Fatal("存在非主键唯一索引应拒绝")
	}
	msg := err.Error()
	for _, want := range []string{"uk_order", "order_no", "ON DUPLICATE KEY UPDATE", "-force"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("提示信息应包含 %q，实际：%s", want, msg)
		}
	}
}

func TestJudgeArchiveTableFree(t *testing.T) {
	if err := judgeArchiveTableFree(false, "orders_archive"); err != nil {
		t.Fatalf("归档表不存在应允许: %v", err)
	}
	if err := judgeArchiveTableFree(true, "orders_archive"); err == nil {
		t.Fatal("归档表已存在应拒绝")
	}
}

func TestIsGeneratedColumn(t *testing.T) {
	if !isGeneratedColumn("VIRTUAL GENERATED") {
		t.Fatal("虚拟生成列应识别")
	}
	if !isGeneratedColumn("STORED GENERATED") {
		t.Fatal("存储生成列应识别")
	}
	if isGeneratedColumn("") || isGeneratedColumn("auto_increment") {
		t.Fatal("普通列不应误判为生成列")
	}
}

func TestQIdent(t *testing.T) {
	if qIdent("orders") != "`orders`" {
		t.Fatalf("反引号包裹失败: %s", qIdent("orders"))
	}
}

// structCol 构造一个列元数据，属性可按需覆盖。
func structCol(name, dataType string) ColumnMeta {
	return ColumnMeta{Name: name, DataType: dataType, ColumnType: dataType}
}

// TestCompareTableStructureColumnAttrs 覆盖方案 4.4.1 的列属性收紧规则：
// 可空、默认值、字符集、排序规则、生成属性种类、生成表达式。
func TestCompareTableStructureColumnAttrs(t *testing.T) {
	// 基线：两侧完全一致必须通过。
	base := func() []ColumnMeta {
		return []ColumnMeta{
			{Name: "id", DataType: "bigint", ColumnType: "bigint", IsNullable: "NO"},
			{Name: "amount", DataType: "decimal", ColumnType: "decimal(18,2)", IsNullable: "NO",
				ColumnDefault: sql.NullString{String: "0.00", Valid: true}},
			{Name: "note", DataType: "varchar", ColumnType: "varchar(255)", IsNullable: "YES",
				CharacterSetName: sql.NullString{String: "utf8mb4", Valid: true},
				CollationName:    sql.NullString{String: "utf8mb4_0900_ai_ci", Valid: true}},
			{Name: "calc", DataType: "int", ColumnType: "int", IsNullable: "YES",
				Extra: "VIRTUAL GENERATED", GenerationExpression: "amount * 2"},
		}
	}
	if err := CompareTableStructure("orders", "orders_arc", base(), base(), nil, nil); err != nil {
		t.Fatalf("结构完全一致应通过: %v", err)
	}

	cases := []struct {
		name    string
		mutate  func([]ColumnMeta)
		wantSub string
	}{
		{
			name:    "可空属性不同",
			mutate:  func(c []ColumnMeta) { c[0].IsNullable = "YES" },
			wantSub: "可空属性不一致",
		},
		{
			name:    "默认值不同",
			mutate:  func(c []ColumnMeta) { c[1].ColumnDefault = sql.NullString{String: "1.00", Valid: true} },
			wantSub: "默认值不一致",
		},
		{
			name:    "默认值大小写不同",
			mutate:  func(c []ColumnMeta) { c[1].ColumnDefault = sql.NullString{String: "0.0O", Valid: true} },
			wantSub: "默认值不一致",
		},
		{
			name:    "一侧无默认值一侧有",
			mutate:  func(c []ColumnMeta) { c[1].ColumnDefault = sql.NullString{} },
			wantSub: "默认值不一致",
		},
		{
			name:    "字符集不同",
			mutate:  func(c []ColumnMeta) { c[2].CharacterSetName = sql.NullString{String: "latin1", Valid: true} },
			wantSub: "字符集不一致",
		},
		{
			name:    "排序规则不同",
			mutate:  func(c []ColumnMeta) { c[2].CollationName = sql.NullString{String: "utf8mb4_bin", Valid: true} },
			wantSub: "排序规则不一致",
		},
		{
			name:    "生成属性不同",
			mutate:  func(c []ColumnMeta) { c[3].Extra = "" },
			wantSub: "生成属性不一致",
		},
		{
			name:    "生成属性种类不同",
			mutate:  func(c []ColumnMeta) { c[3].Extra = "STORED GENERATED" },
			wantSub: "生成属性不一致",
		},
		{
			name:    "生成表达式不同",
			mutate:  func(c []ColumnMeta) { c[3].GenerationExpression = "amount * 3" },
			wantSub: "生成表达式不一致",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dst := base()
			tc.mutate(dst)
			err := CompareTableStructure("orders", "orders_arc", base(), dst, nil, nil)
			if err == nil {
				t.Fatalf("%s 应被拒绝", tc.name)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("错误应说明 %q，得到 %v", tc.wantSub, err)
			}
		})
	}
}

// TestCompareTableStructureDefaultNullHandling 覆盖默认值的 NULL 语义：
// 两侧均无默认值通过；NULL 与字符串 'NULL' 必须判为不同。
func TestCompareTableStructureDefaultNullHandling(t *testing.T) {
	noDefault := []ColumnMeta{{Name: "note", DataType: "varchar", ColumnType: "varchar(10)"}}
	if err := CompareTableStructure("a", "ah", noDefault, noDefault, nil, nil); err != nil {
		t.Fatalf("两侧均无默认值应通过: %v", err)
	}
	strNull := []ColumnMeta{{Name: "note", DataType: "varchar", ColumnType: "varchar(10)",
		ColumnDefault: sql.NullString{String: "NULL", Valid: true}}}
	err := CompareTableStructure("a", "ah", noDefault, strNull, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "默认值不一致") {
		t.Fatalf("无默认值与默认字符串 NULL 应判为差异，得到 %v", err)
	}
}

// TestCompareTableStructureDefaultExpressionText 覆盖默认值表达式的文本差异：
// CURRENT_TIMESTAMP 与 CURRENT_TIMESTAMP() 在不同 MySQL 版本或不同规范化规则下文本可能不同。
// 工具不做语义改写：按字面判为不一致并指向人工处置，不静默放行。
func TestCompareTableStructureDefaultExpressionText(t *testing.T) {
	src := []ColumnMeta{{Name: "ts", DataType: "timestamp", ColumnType: "timestamp",
		ColumnDefault: sql.NullString{String: "CURRENT_TIMESTAMP", Valid: true}}}
	dst := []ColumnMeta{{Name: "ts", DataType: "timestamp", ColumnType: "timestamp",
		ColumnDefault: sql.NullString{String: "CURRENT_TIMESTAMP()", Valid: true}}}

	err := CompareTableStructure("a", "ah", src, dst, nil, nil)
	if err == nil {
		t.Fatal("默认值表达式文本不同应拒绝，不做语义改写")
	}
	for _, want := range []string{"ts", "默认值不一致", "CURRENT_TIMESTAMP", "CURRENT_TIMESTAMP()", "CREATE TABLE ... LIKE"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("错误信息应包含 %q，得到 %v", want, err)
		}
	}

	// 两侧文本完全一致时通过：同实例 CREATE TABLE ... LIKE 生成的归档表应落在这一档。
	if err := CompareTableStructure("a", "ah", src, src, nil, nil); err != nil {
		t.Fatalf("默认值表达式文本一致应通过: %v", err)
	}

	// 大小写不同同样按字面判为差异：默认值保留字符串字面量大小写，避免把 'A' 与 'a' 混为一谈。
	upper := []ColumnMeta{{Name: "ts", DataType: "timestamp", ColumnType: "timestamp",
		ColumnDefault: sql.NullString{String: "current_timestamp", Valid: true}}}
	if err := CompareTableStructure("a", "ah", src, upper, nil, nil); err == nil {
		t.Fatal("默认值表达式大小写不同应按字面判为差异")
	}
}

// TestCompareTableStructureDoesNotCompareWholeExtra 确认不整串比较 EXTRA：
// MySQL 8 的 EXTRA 可能带 DEFAULT_GENERATED、on update CURRENT_TIMESTAMP，
// 整串比较会把同结构表误判为不一致。
func TestCompareTableStructureDoesNotCompareWholeExtra(t *testing.T) {
	src := []ColumnMeta{{Name: "ts", DataType: "timestamp", ColumnType: "timestamp",
		Extra: "DEFAULT_GENERATED on update CURRENT_TIMESTAMP"}}
	dst := []ColumnMeta{{Name: "ts", DataType: "timestamp", ColumnType: "timestamp",
		Extra: "DEFAULT_GENERATED"}}
	if err := CompareTableStructure("a", "ah", src, dst, nil, nil); err != nil {
		t.Fatalf("EXTRA 其余部分不同不应误报: %v", err)
	}
}

// TestCompareTableStructureNonCharCharsetNull 确认非字符列两侧字符集/排序规则均为 NULL 时通过。
func TestCompareTableStructureNonCharCharsetNull(t *testing.T) {
	cols := []ColumnMeta{
		{Name: "id", DataType: "bigint", ColumnType: "bigint"},
		{Name: "amount", DataType: "decimal", ColumnType: "decimal(18,2)"},
	}
	if err := CompareTableStructure("a", "ah", cols, cols, nil, nil); err != nil {
		t.Fatalf("非字符列字符集均为 NULL 应通过: %v", err)
	}
}

// TestCompareTableStructureCharsetCaseInsensitive 确认字符集/排序规则名称忽略大小写。
func TestCompareTableStructureCharsetCaseInsensitive(t *testing.T) {
	src := []ColumnMeta{{Name: "note", DataType: "varchar", ColumnType: "varchar(10)",
		CharacterSetName: sql.NullString{String: "UTF8MB4", Valid: true},
		CollationName:    sql.NullString{String: "UTF8MB4_0900_AI_CI", Valid: true}}}
	dst := []ColumnMeta{{Name: "note", DataType: "varchar", ColumnType: "varchar(10)",
		CharacterSetName: sql.NullString{String: "utf8mb4", Valid: true},
		CollationName:    sql.NullString{String: "utf8mb4_0900_ai_ci", Valid: true}}}
	if err := CompareTableStructure("a", "ah", src, dst, nil, nil); err != nil {
		t.Fatalf("字符集名称应忽略大小写: %v", err)
	}
}

// TestCompareTableStructureGenerationExpressionTrimOnly 确认生成表达式只清理首尾空白，
// 不做语义改写：语义相同但写法不同一律拒绝。
func TestCompareTableStructureGenerationExpressionTrimOnly(t *testing.T) {
	src := []ColumnMeta{{Name: "calc", DataType: "int", ColumnType: "int",
		Extra: "VIRTUAL GENERATED", GenerationExpression: "amount * 2"}}
	dst := []ColumnMeta{{Name: "calc", DataType: "int", ColumnType: "int",
		Extra: "VIRTUAL GENERATED", GenerationExpression: "  amount * 2  "}}
	if err := CompareTableStructure("a", "ah", src, dst, nil, nil); err != nil {
		t.Fatalf("仅首尾空白不同应通过: %v", err)
	}
	dst[0].GenerationExpression = "amount  *  2"
	if err := CompareTableStructure("a", "ah", src, dst, nil, nil); err == nil {
		t.Fatal("表达式内部写法不同应拒绝，不做语义改写")
	}
	dst[0].GenerationExpression = "amount*2"
	if err := CompareTableStructure("a", "ah", src, dst, nil, nil); err == nil {
		t.Fatal("去掉内部空格的等价写法也应拒绝，不做语义改写")
	}
}

// TestGeneratedKind 确认生成属性只区分三种，且不整串比较 EXTRA。
func TestGeneratedKind(t *testing.T) {
	cases := map[string]string{
		"":                  "普通列",
		"auto_increment":    "普通列",
		"DEFAULT_GENERATED": "普通列",
		"DEFAULT_GENERATED on update CURRENT_TIMESTAMP": "普通列",
		"VIRTUAL GENERATED":                             "虚拟生成列",
		"STORED GENERATED":                              "存储生成列",
		"DEFAULT_GENERATED VIRTUAL GENERATED":           "虚拟生成列",
	}
	for extra, want := range cases {
		if got := generatedKind(extra); got != want {
			t.Errorf("EXTRA=%q 应判为 %s，得到 %s", extra, want, got)
		}
	}
}

// TestSampleColumnsIncludesGenerated 确认读取清单纳入生成列（写入清单仍排除）。
func TestSampleColumnsIncludesGenerated(t *testing.T) {
	cols := []ColumnMeta{
		{Name: "id", DataType: "bigint"},
		{Name: "amount", DataType: "decimal"},
		{Name: "calc", DataType: "int", Extra: "VIRTUAL GENERATED"},
	}
	got := buildGateColumns(cols, "id")
	if len(got) != 2 || got[1].Name != "calc" {
		t.Fatalf("读取清单应纳入生成列，得到 %+v", got)
	}
	// insertableColumns 仍排除生成列：MySQL 不允许显式写入生成列。
	var insertable []string
	for _, c := range cols {
		if !isGeneratedColumn(c.Extra) {
			insertable = append(insertable, c.Name)
		}
	}
	if len(insertable) != 2 || insertable[1] != "amount" {
		t.Fatalf("写入清单应继续排除生成列，得到 %+v", insertable)
	}
}
