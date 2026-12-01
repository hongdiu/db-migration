// 配置定义与加载。
//
// 本工具只做两件事：
//   - full_table：整表归档，改名 + 建空表，前提是该表不再写入。
//   - conditional：按条件把老数据搬到归档表，校验通过后按已校验主键清单删源。
//
// 配置校验尽量在启动阶段完成，避免跑到一半才因为主键不存在、条件为空等问题失败。
package main

import (
	"database/sql"
	"fmt"
	"math"
	"os"
	"regexp"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

const (
	ModeFullTable   = "full_table"
	ModeConditional = "conditional"
)

// reportFileMode 是报告与复查 SQL 的文件权限：仅文件所有者可读写。
// Linux/Unix 下由 Go 直接生效；Windows 下 Go 不保存 Unix 权限位，
// 实际可见性取决于 output.dir 的 NTFS ACL，需运维用 icacls 单独收紧（见 README）。
const reportFileMode os.FileMode = 0600

// 标识符只允许字母、数字、下划线，且不能以数字开头。
// 表名、列名会拼进 SQL，必须先过这一关。
var identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type Config struct {
	Database   DBConfig      `yaml:"database"`
	Output     OutputConfig  `yaml:"output"`
	Checkpoint CheckpointCfg `yaml:"checkpoint"`
	Tuning     VerifyTuning  `yaml:"tuning"`
	Tables     []TableCfg    `yaml:"tables"`
	// RuntimeVerifyDB 是运行时打开的只读副本连接，不参与 YAML 解析，也不进表指纹。
	// gate/deep 这两档重活优先走它；nil 表示用主库连接。
	RuntimeVerifyDB *sql.DB `yaml:"-"`
}

type DBConfig struct {
	DSN          string `yaml:"dsn"`
	MaxOpenConns int    `yaml:"max_open_conns"`
	MaxIdleConns int    `yaml:"max_idle_conns"`
	// VerifyDSN 是可选的只读副本连接串，供 gate/deep 这两档重活使用。
	// 不配则用主库连接并打印提示。库级配置，不进表指纹（不影响续跑）。
	VerifyDSN string `yaml:"verify_dsn"`
}

// DeepParallelDefault 是全量取证的默认并发数；上限写死，防止压垮数据库。
const (
	DeepParallelDefault = 4
	DeepParallelMax     = 16
)

// DeepParallel 是全量取证并发数，顶层配置，不进表指纹。
// 用指针区分"未配置"与"显式配 0"（0 视为未配置，回落到默认值）。
type VerifyTuning struct {
	DeepParallel *int `yaml:"deep_parallel"`
}

func (v VerifyTuning) Parallel() int {
	if v.DeepParallel == nil || *v.DeepParallel <= 0 {
		return DeepParallelDefault
	}
	return *v.DeepParallel
}

// EffectiveParallel 返回全量取证实际使用的并发 worker 数。
// 每个 worker 需同时持有源表和归档表两条连接；连接池不够时自动收敛，
// 避免只跑 migrate/verify/purge 的小连接池配置在启动阶段就被拦住。
// 池子小于 2 时返回原值，由 deep 动作报错提示（一个 worker 也要两条连接）。
func (v VerifyTuning) EffectiveParallel(maxOpenConns int) int {
	p := v.Parallel()
	if maxOpenConns < 2 {
		return p
	}
	if p*2 > maxOpenConns {
		return maxOpenConns / 2
	}
	return p
}

type OutputConfig struct {
	Dir string `yaml:"dir"`
}

type CheckpointCfg struct {
	Dir string `yaml:"dir"`
}

type TableCfg struct {
	Name         string    `yaml:"name"`          // 源表名
	Mode         string    `yaml:"mode"`          // full_table 或 conditional
	ArchiveTable string    `yaml:"archive_table"` // 归档表名
	Condition    string    `yaml:"condition"`     // conditional 模式的 WHERE 条件
	KeyColumn    string    `yaml:"key_column"`    // 主键列；留空则自动探测
	BatchSize    int       `yaml:"batch_size"`    // 每批行数
	Verify       VerifyCfg `yaml:"verify"`        // 数值校验字段
}

type VerifyCfg struct {
	// NumericFields 需要做数值校验的列名。类型自动探测，按类型决定精确或容差比对。
	NumericFields []string `yaml:"numeric_fields"`
	// BlockSize 主键分块大小，用于分块计数校验，定位差异落在哪一段。
	BlockSize int64 `yaml:"block_size"`
	// BlockCountMax 分块数量上限。主键跨度可能极大（雪花 ID、时间戳做主键时跨度可达 1e18），
	// 若严格按 BlockSize 切块会产生天文数字个分块，直接把进程撑爆。
	// 超过上限时自动放大块宽，宁可定位精度变粗也不让校验跑不起来。
	BlockCountMax int `yaml:"block_count_max"`
	// AbsTolerance FLOAT 的绝对容差，默认 0.0001。
	// 用指针承载，是为了区分"没配"和"显式配 0"：显式 0 表示零容差（必须完全相等）。
	AbsTolerance *float64 `yaml:"abs_tolerance"`
	// RelTolerance FLOAT 的相对容差，默认 0.00001。
	RelTolerance *float64 `yaml:"rel_tolerance"`
	// DoubleAbsTolerance DOUBLE 的绝对容差，默认 1e-9。
	// DOUBLE 的有效数字比 FLOAT 多一倍以上，用 FLOAT 那组阈值会把它的真实差异放过。
	DoubleAbsTolerance *float64 `yaml:"double_abs_tolerance"`
	// DoubleRelTolerance DOUBLE 的相对容差，默认 1e-12。
	DoubleRelTolerance *float64 `yaml:"double_rel_tolerance"`
	// SampleRounds 抽样轮数，默认 3；设为 0 关闭抽样。
	// 用指针区分"未配置"和"显式配 0"，避免默认值覆盖关闭意图。
	SampleRounds *int `yaml:"sample_rounds"`
	// SampleSize 每轮抽样条数，默认 50；总样本数 = SampleRounds × SampleSize。
	SampleSize *int `yaml:"sample_size"`
}

// Rounds 返回实际抽样轮数（含默认值）。
func (v VerifyCfg) Rounds() int {
	if v.SampleRounds == nil {
		return 3
	}
	return *v.SampleRounds
}

// PerRound 返回实际每轮抽样条数（含默认值）。
func (v VerifyCfg) PerRound() int {
	if v.SampleSize == nil {
		return 50
	}
	return *v.SampleSize
}

// SampleEnabled 是否开启抽样。
func (v VerifyCfg) SampleEnabled() bool {
	return v.Rounds() > 0 && v.PerRound() > 0
}

// toleranceValue 返回容差的最终值；未配置时用默认值。
// 配置用指针承载，是为了让"显式配 0"和"没配"能区分开。
func toleranceValue(v *float64, def float64) float64 {
	if v == nil {
		return def
	}
	return *v
}

// Tolerances 返回两类浮点各自使用的比对阈值。
// 配置里分开存，跑校验时由字段类型自动取对应的一组。
func (v VerifyCfg) Tolerances() Tolerances {
	return Tolerances{
		Float:  Tolerance{Abs: toleranceValue(v.AbsTolerance, 0.0001), Rel: toleranceValue(v.RelTolerance, 0.00001)},
		Double: Tolerance{Abs: toleranceValue(v.DoubleAbsTolerance, 1e-9), Rel: toleranceValue(v.DoubleRelTolerance, 1e-12)},
	}
}

// LoadConfig 读取并校验配置文件。
func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取配置文件失败: %w", err)
	}
	cfg := &Config{}
	if err := yaml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("解析配置文件失败: %w", err)
	}
	if err := cfg.applyDefaults(); err != nil {
		return nil, err
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) applyDefaults() error {
	if c.Database.MaxOpenConns <= 0 {
		c.Database.MaxOpenConns = 10
	}
	if c.Database.MaxIdleConns <= 0 {
		c.Database.MaxIdleConns = 5
	}
	if c.Tuning.DeepParallel != nil && *c.Tuning.DeepParallel > DeepParallelMax {
		return fmt.Errorf("tuning.deep_parallel 不能超过 %d（防止并发压垮数据库）", DeepParallelMax)
	}
	if c.Output.Dir == "" {
		c.Output.Dir = "./migration-output"
	}
	if c.Checkpoint.Dir == "" {
		c.Checkpoint.Dir = "./migration-checkpoints"
	}
	for i := range c.Tables {
		t := &c.Tables[i]
		if t.BatchSize <= 0 {
			t.BatchSize = 5000
		}
		if t.Verify.BlockSize <= 0 {
			t.Verify.BlockSize = 100000
		}
		if t.Verify.BlockCountMax <= 0 {
			t.Verify.BlockCountMax = 1000
		}
		if t.Verify.BlockCountMax > 100000 {
			return fmt.Errorf("tables[%d].verify.block_count_max 不能超过 100000", i)
		}
		// 容差：未配置用默认值，显式配 0 保留为零容差，负数一律拒绝。
		abs := toleranceValue(t.Verify.AbsTolerance, 0.0001)
		rel := toleranceValue(t.Verify.RelTolerance, 0.00001)
		// DOUBLE 的默认阈值比 FLOAT 严一到两个数量级：1e-9 / 1e-12。
		// 与 README 的说明保持一致，不再是"文档写了、代码没有"。
		dabs := toleranceValue(t.Verify.DoubleAbsTolerance, 1e-9)
		drel := toleranceValue(t.Verify.DoubleRelTolerance, 1e-12)
		for _, tc := range []struct {
			name  string
			value float64
		}{
			{"abs_tolerance", abs},
			{"rel_tolerance", rel},
			{"double_abs_tolerance", dabs},
			{"double_rel_tolerance", drel},
		} {
			if tc.value < 0 {
				return fmt.Errorf("tables[%d].verify.%s 不能为负数", i, tc.name)
			}
			// 无穷大与 NaN 也必须拒绝：+Inf 容差会让 compareFloat 的阈值恒为 +Inf，
			// 浮点比对全部恒通过，等于把金额校验整道关掉；NaN 则让比对恒不通过。
			// YAML 里 .inf / .nan 能直接解析成这两个值，不能只靠"不能为负数"拦。
			if math.IsInf(tc.value, 0) || math.IsNaN(tc.value) {
				return fmt.Errorf("tables[%d].verify.%s 必须是有限非负数（当前值 %v）：+Inf 会让浮点比对恒通过，NaN 会让比对恒不通过；金额容差请显式配成有限数值，0 表示零容差", i, tc.name, tc.value)
			}
		}
		// 回写具体值，便于调试与后续取值口径一致。
		t.Verify.AbsTolerance = &abs
		t.Verify.RelTolerance = &rel
		t.Verify.DoubleAbsTolerance = &dabs
		t.Verify.DoubleRelTolerance = &drel
		// 抽样参数：未配置时用方法里的默认值；这里只把显式配置值校验到合法范围。
		rounds := t.Verify.Rounds()
		perRound := t.Verify.PerRound()
		if rounds < 0 {
			return fmt.Errorf("tables[%d].verify.sample_rounds 不能为负数", i)
		}
		if perRound < 0 {
			return fmt.Errorf("tables[%d].verify.sample_size 不能为负数", i)
		}
		if rounds > 100 {
			return fmt.Errorf("tables[%d].verify.sample_rounds 不能超过 100", i)
		}
		if perRound > 10000 {
			return fmt.Errorf("tables[%d].verify.sample_size 不能超过 10000", i)
		}
		// 回写为具体值，便于指纹计算稳定（未配置也固定成默认值）。
		t.Verify.SampleRounds = &rounds
		t.Verify.SampleSize = &perRound
	}
	return nil
}

func (c *Config) validate() error {
	if strings.TrimSpace(c.Database.DSN) == "" {
		return fmt.Errorf("database.dsn 不能为空")
	}
	if len(c.Tables) == 0 {
		return fmt.Errorf("tables 至少要配置一张表")
	}
	seen := make(map[string]bool)
	for i, t := range c.Tables {
		label := fmt.Sprintf("tables[%d]", i)
		if err := t.validate(label); err != nil {
			return err
		}
		key := t.Name + "|" + t.ArchiveTable
		if seen[key] {
			return fmt.Errorf("%s 与前面的表配置重复: %s -> %s", label, t.Name, t.ArchiveTable)
		}
		seen[key] = true
	}
	return nil
}

// maxMySQLIdentLen 是 MySQL 标识符（表名/列名）的长度上限，按字符计而非字节。
const maxMySQLIdentLen = 64

// checkIdentLen 在启动阶段拦截超长标识符，避免建表时才报错。
func checkIdentLen(label, field, name string) error {
	// 按字符数计。当前 identRe 只允许 ASCII，字节数与字符数相同；
	// 仍用 RuneCountInString，避免将来放宽字符集后又变回按字节统计。
	if n := utf8.RuneCountInString(name); n > maxMySQLIdentLen {
		return fmt.Errorf("%s.%s 共 %d 字符，超过 MySQL 标识符 %d 字符上限；请缩短: %q", label, field, n, maxMySQLIdentLen, name)
	}
	return nil
}

func (t *TableCfg) validate(label string) error {
	if !identRe.MatchString(t.Name) {
		return fmt.Errorf("%s.name 不是合法标识符: %q", label, t.Name)
	}
	if !identRe.MatchString(t.ArchiveTable) {
		return fmt.Errorf("%s.archive_table 不是合法标识符: %q", label, t.ArchiveTable)
	}
	if err := checkIdentLen(label, "name", t.Name); err != nil {
		return err
	}
	if err := checkIdentLen(label, "archive_table", t.ArchiveTable); err != nil {
		return err
	}
	if t.Name == t.ArchiveTable {
		return fmt.Errorf("%s 源表和归档表不能同名: %s", label, t.Name)
	}
	if t.KeyColumn != "" && !identRe.MatchString(t.KeyColumn) {
		return fmt.Errorf("%s.key_column 不是合法标识符: %q", label, t.KeyColumn)
	}
	for _, f := range t.Verify.NumericFields {
		if !identRe.MatchString(f) {
			return fmt.Errorf("%s.verify.numeric_fields 含非法列名: %q", label, f)
		}
	}
	switch t.Mode {
	case ModeFullTable:
		if strings.TrimSpace(t.Condition) != "" {
			return fmt.Errorf("%s 全表模式不允许配置 condition", label)
		}
		// 全表模式会建一张"表名__new_empty"的临时空表，MySQL 表名上限 64 字符。
		// 等建表时再失败就晚了，配置校验阶段直接拦住并说清楚。
		const emptySuffix = "__new_empty"
		if n := utf8.RuneCountInString(t.Name) + len(emptySuffix); n > maxMySQLIdentLen {
			return fmt.Errorf("%s.name 加上临时表名后缀 %q 共 %d 字符，超过 MySQL 表名 %d 字符上限；请缩短表名（最多 %d 字符）",
				label, emptySuffix, n, maxMySQLIdentLen, maxMySQLIdentLen-len(emptySuffix))
		}
	case ModeConditional:
		if strings.TrimSpace(t.Condition) == "" {
			return fmt.Errorf("%s 条件模式必须配置 condition", label)
		}
		if err := validateCondition(t.Condition); err != nil {
			return fmt.Errorf("%s.condition 不合法: %w", label, err)
		}
	default:
		return fmt.Errorf("%s.mode 只能是 %s 或 %s，当前为 %q", label, ModeFullTable, ModeConditional, t.Mode)
	}
	return nil
}

// validateCondition 拦截明显危险的 WHERE 条件。
// condition 会被直接拼进 SQL，只允许运维自己写的可信条件，这里做最小白名单检查。
func validateCondition(cond string) error {
	upper := strings.ToUpper(cond)
	if strings.Contains(cond, ";") {
		return fmt.Errorf("不允许分号")
	}
	if strings.Contains(cond, "--") || strings.Contains(cond, "/*") {
		return fmt.Errorf("不允许注释符")
	}
	if strings.Contains(upper, " UNION ") || strings.Contains(upper, "SELECT ") {
		return fmt.Errorf("不允许子查询或 UNION")
	}
	return nil
}
