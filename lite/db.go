// 数据库连接、元数据探测与预检。
//
// 预检尽量做成"探测结果 + 纯决策函数"两段：探测函数只负责查库，
// 决策函数只负责判断，便于单元测试覆盖而不需要真实数据库。
package main

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql"
)

func OpenDB(cfg DBConfig) (*sql.DB, error) {
	db, err := sql.Open("mysql", cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("打开数据库失败: %w", err)
	}
	db.SetMaxOpenConns(cfg.MaxOpenConns)
	db.SetMaxIdleConns(cfg.MaxIdleConns)
	db.SetConnMaxLifetime(time.Hour)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("连接数据库失败: %w", err)
	}
	return db, nil
}

// qIdent 返回带反引号的标识符。配置校验已保证标识符合法。
func qIdent(name string) string {
	if !identRe.MatchString(name) {
		panic(fmt.Sprintf("非法标识符: %q", name))
	}
	return "`" + name + "`"
}

// ColumnMeta 是单列元数据。
type ColumnMeta struct {
	Name     string
	DataType string
	// ColumnType 是带长度/精度的完整类型（如 varchar(255)、decimal(18,2)）。
	// 只比 DataType 会漏掉 varchar(10) 与 varchar(255) 这类差异，结构比对用这一列。
	ColumnType string
	Extra      string
	// IsNullable 取值为 YES / NO，严格比较。
	IsNullable string
	// ColumnDefault 为 NULL 表示"无默认值 / DEFAULT NULL"。
	// 非 NULL 时按字符串字面量原样比较，保留大小写：'A' 与 'a' 必须判为不同。
	ColumnDefault sql.NullString
	// CharacterSetName / CollationName 只对字符类型列有意义，非字符列为 NULL。
	CharacterSetName sql.NullString
	CollationName    sql.NullString
	// GenerationExpression 是生成列的表达式；普通列为空串。
	// 只清理首尾空白，不做语义改写：语义相同但写法不同的表达式一律判为不一致。
	GenerationExpression string
}

// isCharacterType 判断是否为字符类型列。字符集与排序规则只对这类列比较。
func isCharacterType(dataType string) bool {
	switch strings.ToLower(strings.TrimSpace(dataType)) {
	case "char", "varchar", "tinytext", "text", "mediumtext", "longtext", "enum", "set":
		return true
	default:
		return false
	}
}

// generatedKind 只区分"虚拟生成列 / 存储生成列 / 普通列"三种。
// 不整串比较 EXTRA：MySQL 8 的 EXTRA 还可能带 DEFAULT_GENERATED、
// on update CURRENT_TIMESTAMP 等，整串比较会把同结构表误判为不一致。
func generatedKind(extra string) string {
	u := strings.ToUpper(extra)
	switch {
	case strings.Contains(u, "VIRTUAL GENERATED"):
		return "虚拟生成列"
	case strings.Contains(u, "STORED GENERATED"):
		return "存储生成列"
	default:
		return "普通列"
	}
}

// tableColumns 读取表的全部列（按定义顺序）。
//
// 优先读取完整属性（可空、默认值、字符集、排序规则、生成表达式）；
// 旧版本 MySQL 没有 GENERATION_EXPRESSION 列，此时降级为只读基础属性，
// 生成属性种类仍能从 EXTRA 判定，结构比对的其余收紧项不受影响。
func tableColumns(ctx context.Context, db *sql.DB, table string) ([]ColumnMeta, error) {
	cols, err := queryColumns(ctx, db, table, `
		SELECT COLUMN_NAME, DATA_TYPE, COLUMN_TYPE, IFNULL(EXTRA,''),
		       IFNULL(IS_NULLABLE,''), COLUMN_DEFAULT, CHARACTER_SET_NAME, COLLATION_NAME,
		       IFNULL(GENERATION_EXPRESSION,'')
		FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ?
		ORDER BY ORDINAL_POSITION`)
	if err == nil {
		return cols, nil
	}
	// 只在"元数据视图缺列"时降级；权限、连接等其它错误不能被静默吞掉。
	msg := strings.ToLower(err.Error())
	if !strings.Contains(msg, "generation_expression") && !strings.Contains(msg, "unknown column") {
		return nil, err
	}
	return queryColumns(ctx, db, table, `
		SELECT COLUMN_NAME, DATA_TYPE, COLUMN_TYPE, IFNULL(EXTRA,''),
		       IFNULL(IS_NULLABLE,''), COLUMN_DEFAULT, CHARACTER_SET_NAME, COLLATION_NAME, ''
		FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ?
		ORDER BY ORDINAL_POSITION`)
}

// queryColumns 执行列元数据查询并扫描成 ColumnMeta 列表。
func queryColumns(ctx context.Context, db *sql.DB, table, query string) ([]ColumnMeta, error) {
	rows, err := db.QueryContext(ctx, query, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cols []ColumnMeta
	for rows.Next() {
		var c ColumnMeta
		if err := rows.Scan(&c.Name, &c.DataType, &c.ColumnType, &c.Extra,
			&c.IsNullable, &c.ColumnDefault, &c.CharacterSetName, &c.CollationName,
			&c.GenerationExpression); err != nil {
			return nil, err
		}
		cols = append(cols, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(cols) == 0 {
		return nil, fmt.Errorf("表 %s 不存在或无列信息", table)
	}
	return cols, nil
}

// IndexMeta 是单个索引的元数据。
type IndexMeta struct {
	Name    string
	Unique  bool
	Columns []string
}

// tableIndexes 读取表的全部索引（同一索引的多列按 SEQ_IN_INDEX 顺序拼接）。
func tableIndexes(ctx context.Context, db *sql.DB, table string) ([]IndexMeta, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT INDEX_NAME, NON_UNIQUE, IFNULL(COLUMN_NAME, '(表达式)')
		FROM information_schema.STATISTICS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ?
		ORDER BY INDEX_NAME, SEQ_IN_INDEX`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byName := make(map[string]*IndexMeta)
	var order []string
	for rows.Next() {
		var name, col string
		var nonUnique int
		if err := rows.Scan(&name, &nonUnique, &col); err != nil {
			return nil, err
		}
		idx, ok := byName[name]
		if !ok {
			idx = &IndexMeta{Name: name, Unique: nonUnique == 0}
			byName[name] = idx
			order = append(order, name)
		}
		idx.Columns = append(idx.Columns, col)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]IndexMeta, 0, len(order))
	for _, name := range order {
		out = append(out, *byName[name])
	}
	return out, nil
}

// indexSignature 把索引归一化成"是否唯一 + 列序列"。
// 索引名只在表内唯一，跨表允许不同，所以比对时不能按名字比。
func indexSignature(idx IndexMeta) string {
	kind := "普通"
	if idx.Unique {
		kind = "唯一"
	}
	return kind + "(" + strings.Join(idx.Columns, ",") + ")"
}

// indexSignatures 把索引集合归一化并排序，便于忽略顺序后整体比对。
func indexSignatures(idxs []IndexMeta) []string {
	out := make([]string, 0, len(idxs))
	for _, idx := range idxs {
		out = append(out, indexSignature(idx))
	}
	sort.Strings(out)
	return out
}

// CompareTableStructure 比对源表与归档表的列定义（列名、完整类型、顺序、列属性）与索引。
// 条件模式允许复用已存在的归档表（为了中断续跑），但前提是它确实是源表的副本。
// 若列名相同而类型不同，写入时数据库会静默转换，校验又按同一套转换规则比对，
// 可能一路"通过"却已经改了值，所以在搬运前就要拦住。
//
// 列属性比较规则：
//   - 是否可空：严格比较；
//   - 默认值：保留字符串字面量大小写，'A' 与 'a' 判为不同；NULL 表示"无默认值"，
//     两侧同时为 NULL 才相等，NULL 与字符串 'NULL' 判为不同；
//   - 字符集 / 排序规则：仅对字符类型列比较，名称忽略大小写；非字符列两侧均为 NULL 视为相等；
//   - 生成属性：只区分"虚拟生成列 / 存储生成列 / 普通列"，不整串比较 EXTRA；
//   - 生成表达式：只清理首尾空白，不做语义改写。
//
// 报错时必须指出具体列名与两侧取值，不能只说"结构不一致"。
func CompareTableStructure(srcTable, srcArchive string, src, dst []ColumnMeta, srcIdx, dstIdx []IndexMeta) error {
	if len(src) != len(dst) {
		return fmt.Errorf("归档表 %s 与源表 %s 列数不一致：源表 %d 列，归档表 %d 列；请换用与源表结构一致的归档表",
			srcArchive, srcTable, len(src), len(dst))
	}
	for i := range src {
		if !strings.EqualFold(src[i].Name, dst[i].Name) {
			return fmt.Errorf("第 %d 列列名不一致：源表 %s，归档表 %s；请换用与源表结构一致的归档表",
				i+1, src[i].Name, dst[i].Name)
		}
		srcType := src[i].ColumnType
		if srcType == "" {
			srcType = src[i].DataType
		}
		dstType := dst[i].ColumnType
		if dstType == "" {
			dstType = dst[i].DataType
		}
		if !strings.EqualFold(srcType, dstType) {
			return fmt.Errorf("列 %s 类型不一致：源表 %s，归档表 %s；类型不同会在写入时被静默转换，请换用与源表结构一致的归档表",
				src[i].Name, srcType, dstType)
		}
		if err := compareColumnAttrs(srcArchive, src[i], dst[i]); err != nil {
			return err
		}
	}
	// 索引也要一致：归档表缺唯一索引时，依赖唯一键去重的写入行为不同；
	// 多出唯一索引则可能让写入意外命中冲突。索引名跨表允许不同，只比唯一性与列序列。
	srcSigs, dstSigs := indexSignatures(srcIdx), indexSignatures(dstIdx)
	if strings.Join(srcSigs, "|") != strings.Join(dstSigs, "|") {
		return fmt.Errorf("索引不一致：源表 [%s]，归档表 [%s]；索引差异会改变写入与去重行为，请换用与源表结构一致的归档表",
			strings.Join(srcSigs, ", "), strings.Join(dstSigs, ", "))
	}
	return nil
}

// compareColumnAttrs 比对单列在类型之外的属性，错误信息必须带出列名与两侧取值。
func compareColumnAttrs(srcArchive string, s, d ColumnMeta) error {
	if !strings.EqualFold(s.IsNullable, d.IsNullable) {
		return fmt.Errorf("列 %s 可空属性不一致：源表 %s，归档表 %s；请用 CREATE TABLE ... LIKE 重建归档表，或确认差异后人工调整",
			s.Name, nullableLabel(s.IsNullable), nullableLabel(d.IsNullable))
	}

	// 默认值：NULL 表示无默认值；非 NULL 时保留大小写逐字比较。
	if s.ColumnDefault.Valid != d.ColumnDefault.Valid || s.ColumnDefault.String != d.ColumnDefault.String {
		return fmt.Errorf("列 %s 默认值不一致：源表 %s，归档表 %s；"+
			"默认值表达式（如 CURRENT_TIMESTAMP）在不同 MySQL 版本下文本可能不同，"+
			"请用 CREATE TABLE ... LIKE 重建归档表，或以书面记录确认差异后人工调整",
			s.Name, defaultLabel(s.ColumnDefault), defaultLabel(d.ColumnDefault))
	}

	// 字符集与排序规则：仅对字符类型列比较；非字符列两侧均为 NULL，视为相等。
	if isCharacterType(s.DataType) || isCharacterType(d.DataType) {
		if !equalMetaName(s.CharacterSetName, d.CharacterSetName) {
			return fmt.Errorf("列 %s 字符集不一致：源表 %s，归档表 %s；请用 CREATE TABLE ... LIKE 重建归档表",
				s.Name, metaNameLabel(s.CharacterSetName), metaNameLabel(d.CharacterSetName))
		}
		if !equalMetaName(s.CollationName, d.CollationName) {
			return fmt.Errorf("列 %s 排序规则不一致：源表 %s，归档表 %s；请用 CREATE TABLE ... LIKE 重建归档表",
				s.Name, metaNameLabel(s.CollationName), metaNameLabel(d.CollationName))
		}
	}

	// 生成属性只比种类，不整串比较 EXTRA。
	if sk, dk := generatedKind(s.Extra), generatedKind(d.Extra); sk != dk {
		return fmt.Errorf("列 %s 生成属性不一致：源表 %s，归档表 %s；请换用与源表结构一致的归档表",
			s.Name, sk, dk)
	}

	// 生成表达式：只清理首尾空白，不做语义改写。
	if se, de := strings.TrimSpace(s.GenerationExpression), strings.TrimSpace(d.GenerationExpression); se != de {
		return fmt.Errorf("列 %s 生成表达式不一致：源表 %q，归档表 %q；"+
			"表达式只做首尾空白清理，不做语义改写，请用 CREATE TABLE ... LIKE 重建归档表",
			s.Name, se, de)
	}
	return nil
}

func nullableLabel(v string) string {
	if v == "" {
		return "（未知）"
	}
	return v
}

func defaultLabel(v sql.NullString) string {
	if !v.Valid {
		return "NULL（无默认值）"
	}
	return fmt.Sprintf("%q", v.String)
}

func metaNameLabel(v sql.NullString) string {
	if !v.Valid {
		return "NULL"
	}
	return v.String
}

// equalMetaName 比较字符集/排序规则名称：两侧均为 NULL 视为相等，名称忽略大小写。
func equalMetaName(a, b sql.NullString) bool {
	if a.Valid != b.Valid {
		return false
	}
	if !a.Valid {
		return true
	}
	return strings.EqualFold(a.String, b.String)
}

// primaryIndexColumns 取主键列序列（PRIMARY 索引）。探测不到时退回单列 keyCol。
func primaryIndexColumns(idxs []IndexMeta, keyCol string) []string {
	for _, idx := range idxs {
		if strings.EqualFold(idx.Name, "PRIMARY") {
			return idx.Columns
		}
	}
	if keyCol != "" {
		return []string{keyCol}
	}
	return nil
}

// containsAllColumns 判断 cols 是否包含 required 里的全部列（忽略顺序与大小写）。
// required 为空时返回 false：没有主键列可依时，不能盲目豁免任何唯一索引。
func containsAllColumns(cols, required []string) bool {
	if len(required) == 0 || len(cols) == 0 {
		return false
	}
	seen := make(map[string]bool, len(cols))
	for _, c := range cols {
		seen[strings.ToLower(c)] = true
	}
	for _, c := range required {
		if !seen[strings.ToLower(c)] {
			return false
		}
	}
	return true
}

// upsertConflictIndexes 列出会让 ON DUPLICATE KEY UPDATE 命中"主键以外那一行"的唯一索引。
//
// MySQL 的 ON DUPLICATE KEY UPDATE 在任何唯一索引冲突时都会触发，不只是主键。
// 归档表结构复制自源表，源表上的 UNIQUE(order_no) 在归档表上同样存在：
// 若源表某行的 order_no 与归档表里"另一行"相同（源表改过值，或旧行删除后新行复用了该值），
// 写入会按唯一键命中那一行并整行改写，连主键都会被改成新值——归档表里原本已归档的
// 那条记录就此消失，而记录数、求和、最值、非空数、分块计数全都不会变，只有抽样碰巧
// 抽中才看得出。错误数据一旦通过闸门，purge 会按归档表主键清单删掉源表，原值无从恢复。
//
// 包含主键列的唯一索引（如 UNIQUE(id)、UNIQUE(id, tenant)）不引入新的冲突面：
// 主键保证任意两行的主键值必不相同，索引键里带了主键列，两个不同主键的行索引键必然不同，
// 冲突只可能落在主键相同的同一行，效果与主键覆盖一致，不算风险。
func upsertConflictIndexes(idxs []IndexMeta, keyCol string) []IndexMeta {
	primary := primaryIndexColumns(idxs, keyCol)
	var out []IndexMeta
	for _, idx := range idxs {
		if !idx.Unique || strings.EqualFold(idx.Name, "PRIMARY") {
			continue
		}
		if containsAllColumns(idx.Columns, primary) {
			continue
		}
		out = append(out, idx)
	}
	return out
}

// judgeUpsertUniqueIndexes 判定能否安全使用 ON DUPLICATE KEY UPDATE 搬运。
// 只报事实和处置办法，是否继续由调用方按 -force 决定。
func judgeUpsertUniqueIndexes(sourceTable string, idxs []IndexMeta, keyCol string) error {
	conflicts := upsertConflictIndexes(idxs, keyCol)
	if len(conflicts) == 0 {
		return nil
	}
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("源表 %s 上存在不包含主键列的唯一索引。条件模式搬运写入用的是 INSERT ... ON DUPLICATE KEY UPDATE，", sourceTable))
	sb.WriteString("而 MySQL 在任何唯一索引冲突时都会触发它，不只主键：")
	for _, idx := range conflicts {
		sb.WriteString(fmt.Sprintf("\n  - 唯一索引 %s（%s）", idx.Name, strings.Join(idx.Columns, ", ")))
	}
	sb.WriteString("\n一旦源表某行的上述唯一键与归档表里另一行相同（值被改过，或旧行删除后新行复用了该值），")
	sb.WriteString("写入会整行改写归档表里那一行、连主键一起改：归档表丢失一条已归档记录、多出一条新记录。")
	sb.WriteString("\n此时记录数、求和、最值、非空数、分块计数全部相等，抽样没抽中就完全看不出；")
	sb.WriteString("而错误数据一旦过了闸门，purge 会按归档表主键清单删掉源表，被覆盖的原值无法恢复。")
	sb.WriteString("\n处置：确认这些唯一列在搬运期间不会被改值、也不会删除后复用，然后加 -force 继续；")
	sb.WriteString("\n或改用其它搬运方式（例如按主键区间 INSERT IGNORE 后逐行复核），不要依赖该语句的去重语义。")
	return fmt.Errorf("%s", sb.String())
}

// isGeneratedColumn 判断是否为生成列（虚拟或存储），这类列不能显式插入。
func isGeneratedColumn(extra string) bool {
	u := strings.ToUpper(extra)
	return strings.Contains(u, "VIRTUAL GENERATED") || strings.Contains(u, "STORED GENERATED")
}

// insertableColumns 返回可插入的列名（带反引号），过滤掉生成列。
func insertableColumns(ctx context.Context, db *sql.DB, table string) ([]string, error) {
	cols, err := tableColumns(ctx, db, table)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(cols))
	for _, c := range cols {
		if !isGeneratedColumn(c.Extra) {
			out = append(out, qIdent(c.Name))
		}
	}
	return out, nil
}

// PrimaryKeyInfo 是探测到的主键信息。
type PrimaryKeyInfo struct {
	Column   string
	DataType string
}

// listPrimaryKeys 读取表的主键列（按主键内顺序）。只如实反映数据库，不做业务判断：
// 返回空切片表示没有主键，返回多列表示复合主键。
func listPrimaryKeys(ctx context.Context, db *sql.DB, table string) ([]PrimaryKeyInfo, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT k.COLUMN_NAME, c.DATA_TYPE
		FROM information_schema.TABLE_CONSTRAINTS tc
		JOIN information_schema.KEY_COLUMN_USAGE k
		  ON k.CONSTRAINT_NAME = tc.CONSTRAINT_NAME
		 AND k.TABLE_SCHEMA = tc.TABLE_SCHEMA
		 AND k.TABLE_NAME = tc.TABLE_NAME
		JOIN information_schema.COLUMNS c
		  ON c.TABLE_SCHEMA = k.TABLE_SCHEMA
		 AND c.TABLE_NAME = k.TABLE_NAME
		 AND c.COLUMN_NAME = k.COLUMN_NAME
		WHERE tc.TABLE_SCHEMA = DATABASE()
		  AND tc.TABLE_NAME = ?
		  AND tc.CONSTRAINT_TYPE = 'PRIMARY KEY'
		ORDER BY k.ORDINAL_POSITION`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cols []PrimaryKeyInfo
	for rows.Next() {
		var p PrimaryKeyInfo
		if err := rows.Scan(&p.Column, &p.DataType); err != nil {
			return nil, err
		}
		cols = append(cols, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return cols, nil
}

// probePrimaryKey 探测表的主键（只认单列主键）。
func probePrimaryKey(ctx context.Context, db *sql.DB, table string) (*PrimaryKeyInfo, error) {
	cols, err := listPrimaryKeys(ctx, db, table)
	if err != nil {
		return nil, err
	}
	if len(cols) == 0 {
		return nil, fmt.Errorf("表 %s 没有主键，本工具要求有单列整型主键", table)
	}
	if len(cols) > 1 {
		return nil, fmt.Errorf("表 %s 是复合主键（%d 列），本工具暂不支持", table, len(cols))
	}
	return &cols[0], nil
}

// chooseAutoIncrementKey 决定全表模式用哪一列对齐自增值。
// 全表模式只做改名，本来不需要主键；只有"对齐自增值"这一步需要整型单列主键。
// 探测不到（无主键、复合主键、非整型主键）时返回空列名和跳过原因，
// 由调用方打印提示后继续改名，而不是把整表归档卡住。
// 配置了 key_column 却与实际主键不一致，属于配置错误，仍然直接报错。
func chooseAutoIncrementKey(ctx context.Context, db *sql.DB, table, configured string) (string, string, error) {
	cols, err := listPrimaryKeys(ctx, db, table)
	if err != nil {
		return "", "", err
	}
	if len(cols) == 0 {
		if configured != "" {
			return "", "", fmt.Errorf("配置了 key_column=%s，但表 %s 没有主键", configured, table)
		}
		return "", "表没有主键", nil
	}
	if len(cols) > 1 {
		if configured != "" {
			return "", "", fmt.Errorf("配置了 key_column=%s，但表 %s 是 %d 列复合主键", configured, table, len(cols))
		}
		return "", fmt.Sprintf("复合主键（%d 列）", len(cols)), nil
	}
	pk := cols[0]
	if configured != "" && !strings.EqualFold(configured, pk.Column) {
		return "", "", fmt.Errorf("配置的主键 %s 与表实际主键 %s 不一致", configured, pk.Column)
	}
	if NumericKindFromDBType(pk.DataType) != NumericInteger {
		return "", fmt.Sprintf("主键 %s 的类型是 %s", pk.Column, pk.DataType), nil
	}
	return pk.Column, "", nil
}

// judgePrimaryKeyUsable 判断探测到的主键能否用于分批游标。
// 只接受整型单列主键，其他类型明确拒绝并给出处置建议。
func judgePrimaryKeyUsable(configured string, pk *PrimaryKeyInfo) (string, error) {
	if pk == nil {
		return "", fmt.Errorf("未探测到主键")
	}
	if configured != "" && !strings.EqualFold(configured, pk.Column) {
		return "", fmt.Errorf("配置的主键 %s 与表实际主键 %s 不一致", configured, pk.Column)
	}
	if NumericKindFromDBType(pk.DataType) != NumericInteger {
		return "", fmt.Errorf("主键 %s 的类型是 %s，不是整型；分批游标要求整型单列主键，请改用整型主键或联系维护方扩展支持", pk.Column, pk.DataType)
	}
	return pk.Column, nil
}

// DependencyInfo 描述对源表的一个外部依赖。
type DependencyInfo struct {
	Kind string // foreign_key 或 view
	Name string
	Ref  string
}

// probeDependencies 探测引用源表的外键和视图。全表模式改名前必须确认无依赖。
func probeDependencies(ctx context.Context, db *sql.DB, table string) ([]DependencyInfo, error) {
	var deps []DependencyInfo
	fkRows, err := db.QueryContext(ctx, `
		SELECT TABLE_NAME, CONSTRAINT_NAME
		FROM information_schema.KEY_COLUMN_USAGE
		WHERE TABLE_SCHEMA = DATABASE()
		  AND REFERENCED_TABLE_NAME = ?`, table)
	if err != nil {
		return nil, err
	}
	for fkRows.Next() {
		var d DependencyInfo
		if err := fkRows.Scan(&d.Name, &d.Ref); err != nil {
			fkRows.Close()
			return nil, err
		}
		d.Kind = "foreign_key"
		deps = append(deps, d)
	}
	fkRows.Close()
	if err := fkRows.Err(); err != nil {
		return nil, err
	}

	viewRows, err := db.QueryContext(ctx, `
		SELECT TABLE_NAME, VIEW_DEFINITION
		FROM information_schema.VIEWS
		WHERE TABLE_SCHEMA = DATABASE()
		  AND VIEW_DEFINITION LIKE ?`, "%"+table+"%")
	if err != nil {
		return nil, err
	}
	for viewRows.Next() {
		var d DependencyInfo
		if err := viewRows.Scan(&d.Name, &d.Ref); err != nil {
			viewRows.Close()
			return nil, err
		}
		d.Kind = "view"
		deps = append(deps, d)
	}
	viewRows.Close()
	if err := viewRows.Err(); err != nil {
		return nil, err
	}
	return deps, nil
}

// judgeDependenciesAllowed 判断依赖是否允许改名。发现任一依赖就拒绝。
func judgeDependenciesAllowed(deps []DependencyInfo) error {
	if len(deps) == 0 {
		return nil
	}
	var sb strings.Builder
	sb.WriteString("发现对源表的外部依赖，改名会影响这些对象，请先处置：")
	for _, d := range deps {
		sb.WriteString(fmt.Sprintf("\n  - %s: %s (关联 %s)", d.Kind, d.Name, d.Ref))
	}
	return fmt.Errorf("%s", sb.String())
}

// probeTableTriggers 探测源表上的触发器。
// CREATE TABLE ... LIKE 不复制触发器，改名后触发器跟随原表进归档表，
// 而顶替原表名的空表没有任何触发器——业务继续写入原表名时，审计、同步之类的逻辑会静默失效。
func probeTableTriggers(ctx context.Context, db *sql.DB, table string) ([]string, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT TRIGGER_NAME, ACTION_TIMING, EVENT_MANIPULATION
		FROM information_schema.TRIGGERS
		WHERE EVENT_OBJECT_SCHEMA = DATABASE() AND EVENT_OBJECT_TABLE = ?
		ORDER BY TRIGGER_NAME`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name, timing, event string
		if err := rows.Scan(&name, &timing, &event); err != nil {
			return nil, err
		}
		out = append(out, fmt.Sprintf("%s（%s %s）", name, timing, event))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// probeOutboundForeignKeys 探测源表自身向外引用的外键（注意方向：这里查的是本表引用别人）。
// probeDependencies 查的是别人引用本表，用于判断改名会不会牵连别的对象；
// 这里查的是本表的外键定义会不会因 CREATE TABLE ... LIKE 不复制而丢失。
func probeOutboundForeignKeys(ctx context.Context, db *sql.DB, table string) ([]DependencyInfo, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT DISTINCT CONSTRAINT_NAME, REFERENCED_TABLE_NAME
		FROM information_schema.KEY_COLUMN_USAGE
		WHERE TABLE_SCHEMA = DATABASE()
		  AND TABLE_NAME = ?
		  AND REFERENCED_TABLE_NAME IS NOT NULL
		ORDER BY CONSTRAINT_NAME`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DependencyInfo
	for rows.Next() {
		var d DependencyInfo
		if err := rows.Scan(&d.Name, &d.Ref); err != nil {
			return nil, err
		}
		d.Kind = "outbound_foreign_key"
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// probeAutoIncrementColumns 返回表里所有 AUTO_INCREMENT 列。
// MySQL 允许自增列不是主键（只要它是某个索引的第一列），所以只探测主键会漏掉它们。
func probeAutoIncrementColumns(ctx context.Context, db *sql.DB, table string) ([]string, error) {
	rows, err := db.QueryContext(ctx, `
		SELECT COLUMN_NAME
		FROM information_schema.COLUMNS
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND EXTRA LIKE '%auto_increment%'
		ORDER BY ORDINAL_POSITION`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// judgeRenameSideEffects 判断改名会让新表丢掉哪些对象或行为。
// 只列事实并给出处置建议，是否继续由调用方按 -force 决定。
//   - triggers / outFKs：CREATE TABLE ... LIKE 不复制触发器与外键定义；
//   - autoIncCols：自增计数器同样不会复制。只有"被对齐的主键"这一列能在改名后
//     通过 ALTER TABLE ... AUTO_INCREMENT 恢复，其余自增列会从 1 重新发号。
//     alignedKey 为空表示整张表都没做自增值对齐（无整型单列主键）。
func judgeRenameSideEffects(triggers []string, outFKs []DependencyInfo, autoIncCols []string, alignedKey string) error {
	var unsafeAutoInc []string
	for _, col := range autoIncCols {
		if alignedKey == "" || !strings.EqualFold(col, alignedKey) {
			unsafeAutoInc = append(unsafeAutoInc, col)
		}
	}
	if len(triggers) == 0 && len(outFKs) == 0 && len(unsafeAutoInc) == 0 {
		return nil
	}
	var sb strings.Builder
	sb.WriteString("源表上存在改名后新表不会带走的对象（CREATE TABLE ... LIKE 只复制列与索引，不复制触发器、外键定义和自增计数器）：")
	for _, tr := range triggers {
		sb.WriteString(fmt.Sprintf("\n  - 触发器: %s", tr))
	}
	for _, fk := range outFKs {
		sb.WriteString(fmt.Sprintf("\n  - 外键: %s（引用 %s）", fk.Name, fk.Ref))
	}
	for _, col := range unsafeAutoInc {
		sb.WriteString(fmt.Sprintf("\n  - 自增列: %s（新表从 1 重新发号，可能与归档数据或外部引用的编号重复）", col))
	}
	sb.WriteString("\n改名后这些对象会留在归档表上，顶替原表名的新空表没有它们：")
	sb.WriteString("\n触发器对应的业务逻辑不再执行，外键约束也不再拦截孤儿数据，自增列可能重发已用过的编号。")
	sb.WriteString("\n如确认可以接受，请自行在新表上重建，或加 -force 明确承担该后果后继续")
	return fmt.Errorf("%s", sb.String())
}

// tableExists 判断表是否存在于当前库。
func tableExists(ctx context.Context, db *sql.DB, table string) (bool, error) {
	var n int
	err := db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM information_schema.TABLES
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ?`, table).Scan(&n)
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// judgeArchiveTableFree 判断归档表是否不存在（存在则拒绝，不覆盖）。
func judgeArchiveTableFree(exists bool, archiveTable string) error {
	if exists {
		return fmt.Errorf("归档表 %s 已存在，为避免覆盖既有数据已停止；请换一个归档表名或先确认处置旧表", archiveTable)
	}
	return nil
}

// sourceAutoIncrement 读取源表当前的自增计数器；表中没有自增列时返回 0。
// 对齐自增值时要和它取大：删过历史行时 MAX(主键) 会小于计数器，
// 只按 MAX+1 对齐会让新表重新发放已经用过的 id。
func sourceAutoIncrement(ctx context.Context, db *sql.DB, table string) (int64, error) {
	var v sql.NullInt64
	err := db.QueryRowContext(ctx, `
		SELECT AUTO_INCREMENT FROM information_schema.TABLES
		WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ?`, table).Scan(&v)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if !v.Valid {
		return 0, nil
	}
	return v.Int64, nil
}

// maxKeyValue 读取主键最大值，用于全表模式给新空表对齐自增值。
func maxKeyValue(ctx context.Context, db *sql.DB, table, keyCol string) (int64, error) {
	var v sql.NullInt64
	q := fmt.Sprintf("SELECT MAX(%s) FROM %s", qIdent(keyCol), qIdent(table))
	if err := db.QueryRowContext(ctx, q).Scan(&v); err != nil {
		return 0, err
	}
	if !v.Valid {
		return 0, nil // 空表
	}
	return v.Int64, nil
}
