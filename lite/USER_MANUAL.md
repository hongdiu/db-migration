# dbmigration-lite 使用手册

> 本文是**操作手册**：从拿到程序到完成归档，照着步骤做就能跑通。
> 想理解为什么这么设计，看 `README.md`；生产变更怎么排期、谁签字，看 `VERIFICATION_STANDARD.md`；
> 逐项打勾的执行清单，看 `PRODUCTION_CHECKLIST.md`。本文只回答一个问题：**现在我该敲哪条命令。**

---

## 一、先选路径：你要做的是哪件事

| 你要做的事 | 判断标准 | 走哪条路径 |
|-----------|---------|-----------|
| 整张表不再使用，整体归档 | 表已无新增写入（下线业务的历史表、整年的日志表） | **路径 A**（第三节，一条命令） |
| 表还在用，只把老数据挪走 | 业务持续写入，只想归档符合条件的老数据（如一年前的订单） | **路径 B**（第四节，标准五步） |

两条路径都要求：归档表与源表在**同一个数据库**；源表有**单列正整数主键**（全表模式放宽：无主键也能改名，但跳过自增值对齐）。跨库、跨实例本工具不支持。

---

## 二、准备（一次性，约 10 分钟）

### 2.1 构建程序

```bash
cd lite
bash build_test.sh          # 四步全过（格式/静态检查/单测/构建）才算构建成功
```

产物：`lite/bin/dbmigration-lite`（Windows 上是 `bin\dbmigration-lite.exe`）。用 `-h` 确认能列出 `-config / -action / -table / -seed / -force` 五个参数。

### 2.2 最小可用配置

复制 `config.example.yaml` 为 `config.yaml`，按下面改。**条件迁移**的最小配置：

```yaml
database:
  dsn: "user:pass@tcp(127.0.0.1:3306)/appdb?parseTime=true"
  max_open_conns: 10

output:
  dir: ./migration-output        # 校验报告、复查 SQL 输出到这里
checkpoint:
  dir: ./migration-checkpoints   # 进度文件、确认文件存放在这里

tables:
  - name: orders                 # 源表名
    mode: conditional            # 条件迁移
    archive_table: orders_archive
    condition: "created_at < '2024-01-01 00:00:00'"   # 只搬这条条件命中的行
    batch_size: 5000
    verify:
      numeric_fields: [amount, fee]   # 金额/数量列必须列进来，否则校验结论会写明"未核对数值列"
```

**整表归档**的最小配置只需把表节点换成：

```yaml
  - name: logs
    mode: full_table
    archive_table: logs_archive
```

配置要点（逐条都有对应的拒绝逻辑，见第九节）：

| 要点 | 原因 |
|------|------|
| `condition` 用**不随时间变化**的列（如创建时间），不要用"更新时间"这类会被改的列 | 搬运窗口内数据被改会导致校验报差异、流程卡住 |
| 金额、数量等数值列**全部**写进 `numeric_fields` | 漏配的列不会被求和比对，校验结论会如实注明这个缺口 |
| 一个配置可以写多张表，按书写顺序执行 | 某张表失败会中止后续表；想互不影响就分次用 `-table` 指定执行 |
| `tuning.deep_parallel` 不配也行 | 默认 4；连接池不够时跑 `deep` 会自动降并发并提示，不影响其他动作 |

### 2.3 账号要求

- 执行账号需要对该库的表有 `SELECT / INSERT / DELETE / CREATE / ALTER`（改名归档用）、`LOCK TABLES` 视锁策略而定；
- 预检会核对长事务，账号最好有全局 `PROCESS` 权限——没有也能跑，预检会把长事务核对转成人工确认项；
- 报告与确认文件含主键、金额明细和 `SHOW GRANTS` 输出，Linux 下按 `0600` 创建（仅文件所有者可读写）；**Windows 下权限位无效**，需用资源管理器或 `icacls` 把 `output.dir`、`checkpoint.dir` 的 NTFS 权限收紧到运维账号。

---

## 三、路径 A：整表归档（一条命令）

前提：确认这张表**不再有写入**。改名是瞬间完成的，改名后写入会落到顶替原表名的新空表。

```bash
dbmigration-lite -config config.yaml -action migrate -table logs
```

| 步骤 | 工具做什么 | 你需要确认什么 |
|------|-----------|---------------|
| 1 预检 | 检查归档表名未被占用、无外键/视图引用、无触发器与非主键自增列 | 报错时按提示处置；触发器/外键/自增列问题确认可接受后加 `-force`（会留审计记录） |
| 2 建空表 | 复制源表结构（列、主键、索引、字符集） | — |
| 3 对齐自增值 | 新表自增值 = max(源表最大主键+1, 源表当前自增值) | 无整型主键时自动跳过并打印提示 |
| 4 原子改名 | 一条 `RENAME TABLE` 换名，业务无感知 | 看到"全部完成"即结束 |

没有搬运和删除，不存在误删风险。完成后源表数据就在归档表里，原表名由空表继续承接新写入。

---

## 四、路径 B：条件迁移（标准五步）

命令统一为 `dbmigration-lite -config config.yaml -action <动作> [-table 表名]`。`-table` 省略时按配置顺序处理全部表。

### 第 1 步：搬运（不删源）

```bash
dbmigration-lite -config config.yaml -action migrate
```

- 预期：逐表打印命中行数，进度条走到 100%，最后提示"请执行 -action verify 复核"；
- 中途中断（断网、Ctrl+C、进程被杀）**直接重跑同一条命令**，会从断点继续，不重复不遗漏；
- 失败处理：报"唯一索引"错误 → 见第七节第 3 条。

### 第 2 步：校验（只读，可反复跑）

```bash
dbmigration-lite -config config.yaml -action verify          # 全量校验 + 随机抽样
dbmigration-lite -config config.yaml -action sample          # 只跑抽样，每次换一批行，可多跑几次扩大覆盖
```

- 预期：控制台给出结论，并生成复查 SQL 文件（见第六节）。**建议把复查 SQL 贴到数据库客户端亲手跑一遍**，数字对得上再往下走；
- 想复现某次抽查：加 `-seed 4242`（日志和 SQL 文件头部会记录种子）；
- 注意：已有删除进度后不要再跑 `verify`（源表已删了一部分，必然报不一致——这是设计意图）；续跑场景用 `purge` 或 `sample`，它们只看还没删的部分。

### 第 3 步：生产预检（只读，不删数据）

```bash
dbmigration-lite -config config.yaml -action preflight -table orders
```

**必须在终端里直接敲这条命令**：签核是逐项问答，不能用管道喂 y/n，也不适合放进脚本自动跑（工具会拒绝非终端输入，见第七节）。

终端分两组逐项列出核对结果：

- 【自动校验】：主键、外键、触发器、唯一索引、容差、抽样、长事务、主从延迟等由工具查库判定，每项带【通过】/【一票否决】，无需你参与；
- 【需你确认】：工具查不了的业务事实（源表是否冻结写入、归档表是否已备份、磁盘空间是否够等），逐项列出"怎么核实"和"答 y 表示你承诺了什么"。

有【一票否决】时退出码非 0、不进入问答——先按报告处置事实问题（如归档表没数据说明还没搬运，回到第 1 步），再重跑本步。

### 第 4 步：逐项回答 y/n 完成签核

第 3 步没有否决项时，紧接着在同一终端逐项问答：

```
(1/7) 源表已冻结写入
      怎么核实：让业务停止对源表的写入（或整表只读），并核对监控确认冻结期间无新数据写入。
      答 y 表示：你确认 purge 执行期间源表不会被写入。若冻结不实，migrate 之后产生的新修改会被删除，归档表里没有这些新数据，删除后无法恢复。
      请回答 [y/n]: y
```

1. 每项先按"怎么核实"去核实，再答 y（确认）或 n（不确认）；输入了 y/n 以外的内容会提示重试；
2. 全部答 y 后才问确认人姓名（实名，写入签核记录）；
3. 工具自动把签核结果写到 `checkpoint.dir` 下的 `confirm_表名.json`，**无需手工编辑任何文件**，签核时间取实际回答时刻；
4. 任一项答 n：当场汇总哪几项没过、退出码非 0、不写签核文件（已有旧签核会先留档），源表不动；核实后重跑第 3 步。

签核完成后，终端会打印一条完整的 `purge` 命令（程序名与 `-config` 路径按你本次实际输入还原），复制到终端即可执行第 5 步。

**签核文件与配置指纹绑定**：改了条件、批大小或抽样参数后必须重跑预检、重新签核，旧确认作废（旧文件自动留档）。

### 第 5 步：删除

```bash
dbmigration-lite -config config.yaml -action purge -table orders
```

`purge` 内部会**强制重跑**：预检（确认文件不齐直接拒绝，`-force` 绕不过）→ 第一档校验 → 第二档精确闸门（带进度）。任一环节有差异，源表一行都不会动。

- 预期：分批删除带进度条，结束后命中数为 0；
- 删除中断后**直接重跑同一条命令**，工具只校验并删除还没删的部分；
- 删除是唯一不可逆的动作，务必确认第 3、4 步已认真完成。

### 可选加强：单独跑精确闸门 / 全量取证

对特别重要的表，删除前可以额外加档（都是只读动作）：

```bash
dbmigration-lite -config config.yaml -action gate -table orders   # 数据库端全列精确比对，约 3–20 分钟
dbmigration-lite -config config.yaml -action deep -table orders   # 客户端全量逐行取证，约 5–45 分钟
```

时间估算基于 1000 万行规模，差异报告写到 `output.dir`。配了 `database.verify_dsn`（只读副本）这两个动作自动走副本。`purge` 已内置闸门，不加档也安全；这两档是给"值得多看一眼"的核心表准备的。

---

## 五、命令速查

```bash
# 整表归档
dbmigration-lite -config config.yaml -action migrate -table logs

# 条件迁移标准五步
dbmigration-lite -config config.yaml -action migrate
dbmigration-lite -config config.yaml -action verify
dbmigration-lite -config config.yaml -action preflight -table orders   # 同一终端逐项回答 y/n 完成签核
dbmigration-lite -config config.yaml -action purge -table orders

# 只跑抽样，反复执行扩大覆盖；-seed 固定种子可复现
dbmigration-lite -config config.yaml -action sample
dbmigration-lite -config config.yaml -action sample -seed 4242

# 可选精确校验档
dbmigration-lite -config config.yaml -action gate -table orders
dbmigration-lite -config config.yaml -action deep -table orders
```

| 参数 | 含义 | 默认 |
|------|------|------|
| `-config` | 配置文件路径 | `config.yaml` |
| `-action` | `migrate / verify / sample / gate / deep / purge / preflight` 七选一 | 必填 |
| `-table` | 只处理指定表；省略则按配置顺序处理全部表 | 全部表 |
| `-seed` | 抽样种子；不指定则每次自动换，指定则可复现 | 自动 |
| `-force` | 放行三处默认拒绝的危险操作（见第九节）；对预检门禁无效 | 不放行 |

退出码：`0` 成功；非 `0` 失败（含 purge 发现差异、预检一票否决）。脚本接入时以此判断。

---

## 六、输出文件速查

| 文件（在 `output.dir`，除非注明） | 谁生成 | 内容 |
|------|--------|------|
| `review_表名_时间.sql` | verify（purge 校验失败时也出） | 可手工执行的核对 SQL：两边求和/最值/非空数、容差判定、抽中行逐字段比对 |
| `sample_表名_seed种子_时间.sql` | sample | 本轮抽样清单与比对 SQL，头部记录种子 |
| `preflight_表名_时间.md` | preflight | 预检报告：逐项【通过】/【一票否决】/【需人工确认】 |
| `gate_表名_时间.txt` | gate | 差异块清单（主键区间级） |
| `deep_表名_时间.txt` | deep | 逐条差异明细（含"取证并发"数；差异超 1 万条会标注截断） |
| `confirm_表名.json`（在 `checkpoint.dir`） | 交互式签核（preflight 内） | 逐项 y/n 签核结果，工具自动写入、无需手工编辑；供 purge 门禁校验（旧文件留档为 `.指纹`） |
| `cp_表名.json`（在 `checkpoint.dir`） | 工具自动 | 搬运/删除进度，**不要手工删除**（见第八节） |
| `force_表名.json`（在 `checkpoint.dir`） | 加 `-force` 时 | 放行审计记录：时间、场景、配置指纹 |

差异怎么读（gate/deep 报告通用）：`主键 X：源表独有` = 这行没搬过去（漏搬）；`主键 X：归档独有` = 源表已没有（可能业务删过）；`主键 X 字段 f：源=a 目标=b` = 两边同一行某字段值不同。只要报告非空，**不要执行删除**，先排查原因。

---

## 七、常见报错与处理

| 报错关键词 | 真实原因 | 处理 |
|-----------|---------|------|
| `表 xxx 没有主键` | 多半是**这张表在库里不存在**（配置表名写错、库名不对），其次才是真的没主键 | 先核对配置里的 `name` 与连接的库 |
| `交互式签核需要终端输入` | 用管道/脚本喂了输入，或在非终端环境跑 preflight | 在终端里直接敲 preflight 命令，逐项手动答 y/n；工具不接受脚本代签 |
| `有 N 项未确认` / `请回答 [y/n]` 反复提示 | 某项答了 n，或输入了 y/n 以外的字符 | 按提示逐项核实后重跑 preflight；答 n 会当场列出未过的项，不会写签核文件 |
| `还有 N 项未人工确认` / `缺少 confirmed_by` | 签核没完成就执行了 purge | 在终端执行 preflight 重新逐项签核；不要手工编辑签核文件 |
| `指纹 ... 与当前配置不一致` | 改过条件/批大小/抽样参数后跑校验或 purge | 重新走第 3、4 步（预检 + 签核）；搬运进度失效同理，确认后重跑 migrate |
| `唯一索引 ... 拒绝搬运` | 存在不包含主键列的唯一索引（如 `UNIQUE(order_no)`） | 确认业务上该值不会在搬运窗口内被改/复用后，加 `-force`；含主键列的索引（如 `UNIQUE(id, tenant)`）默认放行，不受影响 |
| `触发器 / 外键 / 自增列 ... 拒绝改名` | 全表模式源表带这些对象，改名后不会跟随 | 逐项确认可接受后加 `-force` |
| `抽样已关闭 ... 拒绝删除` | purge 发现 `sample_rounds/sample_size` 为 0 | 别去改抽样参数（会变指纹），本次加 `-force` 放行 |
| `一票否决`（入向 CASCADE/SET NULL 外键、主键 ≤0、进度指纹不符、临时表残留） | 预检查出硬性风险 | 按预检报告逐项处置，**无任何绕过手段** |
| `连接池 N 条，全量取证并发由 X 降为 Y` | 这是提示不是错误 | 想要原并发就调大 `max_open_conns`，否则继续 |
| `全量取证至少需要 2 条连接` | `max_open_conns` 配成了 0 或 1 | 调大连接池后重跑 deep |

---

## 八、中断与续跑

| 场景 | 怎么做 |
|------|--------|
| 搬运（migrate）中断 | 重跑同一条命令，从断点继续 |
| 删除（purge）中断（含进程死在"已删但进度未写"的空档） | 重跑同一条命令；工具会读删除意图，自动判定该批是否已删，不会重复删也不会漏删 |
| 删除后想再抽查 | 跑 `sample`（自动只抽未删除部分），**不要跑 verify**（必然报不一致，是设计意图） |
| 全部删完后再跑 purge | 提示已完成并跳过（仅对同一配置指纹有效） |
| **任何时候都不要**删 `cp_表名.json` 重来 | 删了进度文件会从头校验，而已删的数据回不来，两侧永远对不上，反而卡死 |

---

## 九、红线与放行边界

**这五件事没有任何绕过手段（`-force` 也不行）：**

1. 预检一票否决项（级联外键、主键非正数、进度指纹不符、临时空表残留等）；
2. 人工确认门禁（确认文件必须指纹一致、确认人非空、逐项 `true`、签核时间有效；这些由 preflight 的逐项 y/n 问答写入，不接受手工编辑文件绕过）；
3. 绝不按筛选条件删——只删"已校验通过的那批主键"；
4. 绝不清表（`TRUNCATE`）——全量搬完也按主键分批删；
5. 校验不通过绝不删源——差一行都停。

**`-force` 只放行三处**：条件模式源表带不含主键列的唯一索引；全表模式源表带触发器/外键/非主键自增列；purge 时抽样被关闭。每次放行都写审计记录，且**授权不自动沿用**——下次执行仍需再次显式加 `-force`。

**两条使用纪律：**

1. 先拿非核心表完整走一遍五步，确认你能看懂复查 SQL、数据对得上，再上核心表；
2. 生产执行按 `PRODUCTION_CHECKLIST.md` 逐项打勾，档位选择与签核要求按 `VERIFICATION_STANDARD.md`。
