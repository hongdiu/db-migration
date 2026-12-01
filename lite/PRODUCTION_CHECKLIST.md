# db-migration 生产执行检查清单（有条件可用版）

> 占位符：`<库>`、`<源表>`、`<归档表>`、`<主键>`、`<条件>`（如 `created_at < '2025-01-01'`）。
> 所有 SQL 先 `USE <库>;` 执行。凡标【停止】的项，未处理完不得进入下一步。
>
> **工具化**：本清单的一票否决条目已落进工具——执行 `dbmigration-lite -config config.yaml
> -action preflight -table <源表>` 可自动核对大部分条目并生成人工确认清单
> （`confirm_<源表>.json`），`purge` 删除前会强制复查。详见 README 2.3 节与文末"一票否决清单"的工具化标注。

---

## 阶段 0：版本与构建（防“拿错构建”）

- [ ] **0.1 提交状态确认**
```powershell
cd d:\golang\workspace\src\db-migration
git status --short
git log --oneline -3
```
**通过**：工作区干净，部署用的 commit 明确（当前仍有 6 个文件在暂存区未提交，先提交再构建）。
**不通过**：有未提交改动 → 先提交并打 tag，否则【停止】。

- [ ] **0.2 构建与自检**
```powershell
cd lite
gofmt -l .
go vet ./...
go test . -count=1
go build -o .\bin\dbmigration-lite.exe .
.\bin\dbmigration-lite.exe -h
```
**通过**：gofmt 无输出、vet/test/build 退出码均为 0、`-h` 能列出 `-config/-action/-table/-seed/-force`。
**不通过**：【停止】。

---

## 阶段 1：迁移前检查（数据库事实核对）

- [ ] **1.1 主键形态**
```sql
SELECT COLUMN_NAME, DATA_TYPE, COLUMN_TYPE, EXTRA
FROM information_schema.COLUMNS
WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = '<源表>' AND COLUMN_KEY = 'PRI';
```
**通过**：恰好 1 行；`DATA_TYPE` 属于整数类型；`COLUMN_TYPE` 不含 `unsigned`（若含，继续用 1.2 判上限）。
**不通过**：复合主键/非整数主键 → 条件模式【停止】。

- [ ] **1.2 主键取值范围**
```sql
SELECT COUNT(*) AS bad_rows, MIN(<主键>) AS min_key, MAX(<主键>) AS max_key
FROM <源表> WHERE (<条件>);
```
**通过**：`bad_rows = 0`、`min_key >= 1`、`max_key <= 9223372036854775806`。
**不通过**：存在 ≤0 的主键 → 工具会拒绝且不可 `-force`，先修数据或改全表模式；主键超 int64 →【停止】。

- [ ] **1.3 入向外键与删除规则（最关键）**
```sql
SELECT rc.CONSTRAINT_NAME, rc.TABLE_NAME AS child_table,
       rc.REFERENCED_TABLE_NAME, rc.DELETE_RULE, rc.UPDATE_RULE
FROM information_schema.REFERENTIAL_CONSTRAINTS rc
WHERE rc.CONSTRAINT_SCHEMA = DATABASE()
  AND rc.REFERENCED_TABLE_NAME = '<源表>';
```
**通过**：0 行。
**不通过**：出现 `CASCADE` / `SET NULL` → `purge` 会静默删改子表数据，【停止】；出现 `RESTRICT` / `NO ACTION` → 删除会被外键拦住导致中断，先与业务/ DBA 确认后再执行，否则【停止】。

- [ ] **1.4 源表触发器**
```sql
SELECT TRIGGER_NAME, ACTION_TIMING, EVENT_MANIPULATION, ACTION_STATEMENT
FROM information_schema.TRIGGERS
WHERE EVENT_OBJECT_SCHEMA = DATABASE() AND EVENT_OBJECT_TABLE = '<源表>';
```
**通过**：条件模式下 0 行。
**不通过**：有 `DELETE` 触发器 → `purge` 的删除会触发额外写入，【停止】（除非已评估并接受）；全表模式需 `-force` 并确认改名后触发器留在归档表。

- [ ] **1.5 非主键唯一索引（防 upsert 整行覆盖）**
```sql
SELECT INDEX_NAME, GROUP_CONCAT(COLUMN_NAME ORDER BY SEQ_IN_INDEX) AS cols
FROM information_schema.STATISTICS
WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = '<源表>' AND NON_UNIQUE = 0
GROUP BY INDEX_NAME;
```
**通过**：每个唯一索引的列集合都包含主键列（如 `UNIQUE(id, tenant)`）。
**不通过**：存在不含主键列的 `UNIQUE(order_no)` 之类 → 工具会默认拒绝；**不得为了跑通而加 `-force`**，【停止】并先评估（`ON DUPLICATE KEY UPDATE` 可能整行改写归档表另一行，行数校验发现不了）。

- [ ] **1.6 归档表与临时表状态**
```sql
SELECT TABLE_NAME FROM information_schema.TABLES
WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME IN ('<归档表>', '<源表>__new_empty');
```
**通过**：两条都不存在（全新搬运）；若 `<归档表>` 存在，必须确认是**同一配置指纹**的中断续跑。
**不通过**：存在来源不明的归档表或 `__new_empty` 残留 → 先人工核对，【停止】。

- [ ] **1.7 容量与长事务**
```sql
SELECT TABLE_NAME, TABLE_ROWS,
       ROUND(DATA_LENGTH/1024/1024,1) AS data_mb,
       ROUND(INDEX_LENGTH/1024/1024,1) AS idx_mb
FROM information_schema.TABLES
WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = '<源表>';

SELECT trx_mysql_thread_id, trx_started,
       TIMESTAMPDIFF(SECOND, trx_started, NOW()) AS secs, trx_state,
       LEFT(trx_query,80) AS q
FROM information_schema.INNODB_TRX ORDER BY trx_started LIMIT 20;
```
**通过**：磁盘剩余 ≥ 源表 data+idx 的 1.2 倍；无长时间运行且涉及 `<源表>` 的事务（全表模式 `RENAME` 尤其怕长事务）。
**不通过**：空间不足/有长事务 → 暂停，【停止】。

- [ ] **1.8 主从与 binlog（生产必看）**
```sql
SHOW VARIABLES LIKE 'log_bin';
SHOW BINARY LOGS;
SHOW REPLICA STATUS\G   -- 8.0.22+；老版本用 SHOW SLAVE STATUS\G
```
**通过**：已知 binlog 增长速度；`Seconds_Behind_Source < 10` 且无持续扩大趋势。
**不通过**：延迟大或磁盘紧张 → 调小 `batch_size` 并延后执行，否则【停止】。

---

## 阶段 2：配置项确认（手工逐项打勾）

- [ ] **2.1 基本项**
```powershell
Get-Content .\config.yaml
```
确认：`database.dsn` 指向目标库；`tables[].name/mode/archive_table/condition/key_column` 正确；条件只用**不会随时间变化**的列。
**不通过**：条件列会被业务更新 →【停止】。

- [ ] **2.2 金额/数量列全覆盖**
```sql
SELECT COLUMN_NAME, DATA_TYPE, NUMERIC_PRECISION, NUMERIC_SCALE
FROM information_schema.COLUMNS
WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = '<源表>'
  AND DATA_TYPE IN ('tinyint','smallint','mediumint','int','bigint',
                    'decimal','numeric','float','double','real')
ORDER BY ORDINAL_POSITION;
```
**通过**：查询结果中所有金额/数量列都出现在 `verify.numeric_fields` 里。
**不通过**：漏配任何一个 → 该列只剩抽样兜底，【停止】补齐。

- [ ] **2.3 容差**
确认四个值：`abs_tolerance`、`rel_tolerance`、`double_abs_tolerance`、`double_rel_tolerance`。
**通过**：全部是**有限正数**（如 1e-4/1e-5/1e-9/1e-12），且与业务精度匹配。
**不通过**：出现 `+Inf`、`.nan`、负值 → 工具会拒绝启动并指出字段（负数、无穷大与 NaN 均被拦截），改掉后重跑；数值是否与业务精度匹配仍需人工确认。

- [ ] **2.4 抽样与分块**
**通过**：`sample_rounds > 0` 且 `sample_size > 0`（否则 purge 默认拒绝删除）；建议 `rounds × size ≤ 10000` 以避免降级为全表扫主键；`block_size`/`block_count_max` 用默认 100000/1000 即可。
**不通过**：抽样关闭仍要删除 →【停止】（除非明确接受并用 `-force`，需评审）。

- [ ] **2.5 输出与进度目录**
**通过**：`output.dir`、`checkpoint.dir` 可写；目录权限仅限运维账号（复查 SQL 含主键与金额聚合）。程序写出的报告与 SQL 在 Linux 下为 `0600`；Windows 下 Go 不保存 Unix 权限位，权限位无效，须用 `icacls` 收紧 NTFS ACL 到运维账号。
**不通过**：【停止】。

- [ ] **2.6 账号最小权限**
```sql
SHOW GRANTS FOR CURRENT_USER();
```
**通过（条件模式）**：`SELECT` 源表、`DELETE` 源表、`CREATE` 库、`SELECT/INSERT/UPDATE/DELETE` 归档表。
**通过（全表模式）**：额外 `ALTER`、`DROP`、`CREATE`（`RENAME TABLE` 需要）。
**不通过**：账号带 `DROP` 到整库等过大权限 → 收紧后再执行，【停止】。

---

## 阶段 3：迁移执行与当场核对

- [ ] **3.1 冻结写入**
让业务停止对 `<源表>` 的写（或整表只读），记录冻结开始时间。
**通过**：业务确认 + 监控无写入。
**不通过**：无法冻结 →【停止】（这是硬前提，`purge` 会删掉 migrate 之后的新修改）。

- [ ] **3.2 归档表先备份（全新时不适用，续跑时必须）**
```powershell
mysqldump --single-transaction <库> <归档表> > .\backup\<归档表>_before_purge.sql
```
**通过**：文件非空且可解析。
**不通过**：【停止】。

- [ ] **3.3 执行搬运**
```powershell
.\bin\dbmigration-lite.exe -config .\config.yaml -action migrate -table <源表> 2>&1 |
  Tee-Object -FilePath .\logs\<源表>_migrate.log
echo $LASTEXITCODE
```
**通过**：退出码 0；日志出现"搬运完成"且行数核对一致；进度结束为 100%。
**不通过**：出现"行数不一致 / 搬运失败 / 主键存在小于等于 0" →【停止】，不要继续。

- [ ] **3.4 立即做一次独立核对**
```sql
SELECT (SELECT COUNT(*) FROM <源表> WHERE (<条件>)) AS src_rows,
       (SELECT COUNT(*) FROM <归档表>) AS arc_rows;
```
**通过**：两值相等。
**不通过**：【停止】。

---

## 阶段 4：验证（多种子 verify + 独立抽样）

- [ ] **4.1 多个种子跑 verify（每个种子都是一次独立抽样）**
```powershell
foreach ($s in 4242,4243,4244) {
  .\bin\dbmigration-lite.exe -config .\config.yaml -action verify -table <源表> -seed $s 2>&1 |
    Tee-Object -FilePath ".\logs\<源表>_verify_$s.log"
  if ($LASTEXITCODE -ne 0) { Write-Host "STOP: verify seed $s failed"; break }
}
```
**通过**：三次均退出码 0，结论是"校验全部通过"，且**没有**"抽样已关闭/未配置数值列"字样。
**不通过**：任一次失败，或结论里出现"未配置数值列/抽样已关闭" →【停止】。

- [ ] **4.2 再跑两次独立抽样**
```powershell
.\bin\dbmigration-lite.exe -config .\config.yaml -action sample -table <源表> -seed 7777
.\bin\dbmigration-lite.exe -config .\config.yaml -action sample -table <源表> -seed 8888
```
**通过**：均通过；控制台会写明实际抽样范围。
**不通过**：【停止】。

- [ ] **4.3 手工抽查复查 SQL（关键兜底）**
打开 `output.dir` 下最新的 `review_<源表>_*.sql`，在只读连接执行：
- 记录数、非空数；
- 每个金额列的 `SUM/MIN/MAX`；
- 抽中的 150 行左右逐字段回读对比（文件里已生成好 SQL）。

**通过**：与工具判定一致；抽样行字段完全一致。
**不通过**：【停止】。

- [ ] **4.4 归档表备份（purge 前最后一道保险）**
```powershell
mysqldump --single-transaction <库> <归档表> > .\backup\<归档表>_verified.sql
```
**通过**：备份完成、大小合理。
**不通过**：【停止】。

---

## 阶段 5：删除前二次确认（一票否决区）

> **第二档精确闸门已内置在 purge 里**：阶段 4 的第一档校验通过后，`purge` 会自动再跑一遍数据库端全列精确比对（`gate`），逐块显示进度，任一差异即拒删。因此本阶段的"行数/金额汇总一致"是第一道关，`purge` 内置的精确闸门是第二道关，两道都过才真正删数据。若想单独先看精确结果，可在跑 `purge` 前手动执行一次 `-action gate -table <源表>`（只读、不删）。

| 检查 | SQL / 命令 | 通过标准 | 不通过 |
|---|---|---|---|
| 5.1 行数 | `SELECT COUNT(*) FROM <源表> WHERE (<条件>); SELECT COUNT(*) FROM <归档表>;` | 相等 | 【停止】 |
| 5.2 金额汇总 | `SELECT SUM(<金额列>), COUNT(<金额列>) FROM <源表> WHERE (<条件>);` 对归档表同样执行 | 相等（或在容差内） | 【停止】 |
| 5.3 进度文件 | `Get-ChildItem .\migration-checkpoints` 后查看 `cp_<源表>.json` | `stage=copied`、`fingerprint` 与当前配置一致 | 指纹不同/状态异常 →【停止】，不得手改进度掩盖 |
| 5.4 新写入 | `SELECT COUNT(*) FROM <源表> WHERE (<条件>) AND <主键> > <归档最大主键>;` | 0 | >0 →【停止】，重新 migrate |
| 5.5 冻结仍有效 | 业务确认 + 监控 | 仍无写入 | 【停止】 |
| 5.6 精确闸门 | `purge` 自动执行（或手动 `-action gate -table <源表>`），逐块进度 | 全部块一致、无差异块报告 | 有差异块 →【停止】，查 `gate_*.txt` 报告 |

---

## 阶段 6：执行删除

- [ ] **6.1 小批量试跑**
把 `batch_size` 临时调到 1000–5000，执行：
```powershell
.\bin\dbmigration-lite.exe -config .\config.yaml -action purge -table <源表> 2>&1 |
  Tee-Object -FilePath .\logs\<源表>_purge.log
echo $LASTEXITCODE
```
**通过**：日志先打印"校验通过"，再分批删除，最终"删除完成"；退出码 0。
**不通过**：出现"校验未通过 / 两侧未对齐 / 拒绝删除 / 外键错误 / 唯一键错误" → 立即【停止】，按日志定位；不要手工删数据“绕过”。

- [ ] **6.2 中途异常的中止规则**
若进程中断或某批失败：**不要删进度文件**。重新执行 `purge`，让工具按删除意图恢复；只有出现"无法自动判定"时才人工核对进度文件与源表/归档表区间行数。

---

## 阶段 7：事后核对与收尾

- [ ] **7.1 源表残留**
```sql
SELECT COUNT(*) FROM <源表> WHERE (<条件>);          -- 期望 0
SELECT COUNT(*) FROM <归档表>;                      -- 期望 = 阶段 3.4 的 src_rows
```
**不通过**：残留 >0 或归档行数减少 →【停止】排查。

- [ ] **7.2 新数据不受影响**
```sql
SELECT COUNT(*) FROM <源表> WHERE NOT (<条件>);      -- 期望 = 原不命中行数
SELECT MIN(<主键>), MAX(<主键>) FROM <源表>;
```
**通过**：不命中行数未变；自增主键未被重置（新表自增从 max+1 继续）。

- [ ] **7.3 归档表保留**
**通过**：归档表设为只读/限制账号，保留期内不删；记录保留截止日期与备份路径。
**不通过**：无备份且要立即清理 →【停止】。

- [ ] **7.4 解除冻结**：业务恢复写入，观察错误日志与主从延迟 30 分钟。

---

## 一票否决清单（命中任一条，禁止执行 purge）

> 工具化说明：条件模式下，下面大部分条目已由 `-action preflight` 自动核对（能查库的查库判定，
> 只有业务事实需要人工）。`purge` 在删除前会**强制重跑**这套核对：一票否决项直接拒绝，
> 需人工确认的项要求确认文件 `confirm_<源表>.json` 逐项签字（指纹绑定，改配置需重新确认），
> 这道门禁**不可用 `-force` 绕过**。清单条目后的标注含义：
> 【自动-否决】工具查库判定，命中即拒绝；【自动-人工】工具查库列事实，需在确认文件签字；
> 【人工】工具查不了业务事实，必须人工核实并在确认文件签字。

| # | 条目 | 工具核对方式 |
|---|------|-------------|
| 1 | 源表无法冻结写入，或条件列会被业务更新 | 【人工】确认文件 `freeze_writes` / `condition_columns_stable` |
| 2 | 入向外键存在 `CASCADE` / `SET NULL`；或存在 `RESTRICT` 且未协调 | 【自动-否决】级联规则查库判定；【自动-人工】`RESTRICT` 转确认文件 `restricted_fk_coordinated` |
| 3 | 源表有 `DELETE` 触发器（条件模式） | 【自动-人工】查库列出触发器，评估后在 `delete_trigger_evaluated` 签字 |
| 4 | 主键非单列整数，或存在 ≤0 的值，或 `UNSIGNED BIGINT` 超过 int64 | 【自动-否决】形态与取值范围查库判定 |
| 5 | 存在不含主键列的唯一索引且打算用 `-force` 硬跑 | 【自动-人工】查库列出冲突索引，评估后在 `unique_indexes_evaluated` 签字 |
| 6 | `numeric_fields` 未覆盖全部金额/数量列 | 【自动-人工】查库列出未配置的数值列，逐列确认后在 `numeric_columns_confirmed` 签字 |
| 7 | 容差出现 `+Inf` / `NaN` / 负数 | 【自动-否决】配置加载即拒绝；报告列出实测值供核对业务精度 |
| 8 | 抽样被关闭（`rounds`/`size` 为 0） | 【自动-否决】预检报告标否决；确需关闭时按原有 `-force` 语义放行并记审计 |
| 9 | `verify` 任一失败，或控制台提示"抽样已关闭/未配置数值列" | 【自动-否决】purge 内置强制校验，失败即拒 |
| 10 | 源表/归档表行数或金额汇总不一致；归档表未备份 | 【自动-否决】行数/汇总由 purge 校验兜底；【人工】备份完成后在 `archive_backup_done` 签字 |
| 11 | 进度文件指纹与当前配置不一致 | 【自动-否决】查库比对指纹 |
| 12 | 全表模式下：存在视图引用、入向外键、触发器、非主键自增列，或 `__new_empty` 残留 | 【自动-否决/自动-人工】`preflight` 支持全表模式：残留与依赖查库判定；副作用列出后评估，migrate 按 `-force` 语义放行并记审计 |

---

## 回滚路径（事前写进变更单）

- **尚未 purge**：源表未动，直接丢弃归档表与进度文件即可，业务无感。
- **已 purge、条件模式**：从阶段 4.4 的归档备份或归档表回灌：
```sql
-- 先确认源表已无这批主键，再回灌；列清单显式写出
INSERT INTO <源表> (<列1>,<列2>,...,<主键>)
SELECT <列1>,<列2>,...,<主键> FROM <归档表>
WHERE (<条件>);
```
回灌后必须重跑 `SELECT COUNT(*)` 与金额汇总核对。
- **全表模式**：确认新表仍为空后：
```sql
RENAME TABLE <源表> TO <源表>_empty_new,
             <归档表> TO <源表>;
```

---

## 适用范围再确认（与清单配套）

- 本清单保证的是：**行级存在性 + 金额汇总 + 非空数 + 分块计数 + 约 150×N 行抽样**一致。
- **不能保证**：非数值字段逐行完全等价、同一分块内金额互换、子表/触发器无连带影响、归档表长期完整性。
- 若这些“不能保证”的业务影响不可接受，优先改用**全表模式**（原子 `RENAME`，不走删除逻辑），或额外加一套逐行校验脚本。
