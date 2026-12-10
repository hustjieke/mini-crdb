# mini-crdb 功能拆解、任务分解与排期

> 版本：v0.7　日期：2026-12-10
> 配套文档：[architecture.md](architecture.md)（架构设计）、[lsm-design.md](lsm-design.md)（mini-LSM 实现级设计）、[reading-list.md](reading-list.md)（论文阅读清单）、[review-2026-11-18.md](review-2026-11-18.md)（评审意见与处理状态）
> v0.7 变更：§7 补实际进度记录（W2 滑期约 1 周，由 W6 元旦缓冲吸收）。
> v0.6 变更：WBS 每周挂上对应论文（详见 reading-list.md）。
> v0.5 变更（按第四轮评审 §9）：采纳 P1-R4-1（水位取值规则写死进 W3–W5）、P1-R4-2（memtable 改无锁跳表）；修正排期口径——**M1 收口至 W6 末（2027-01-01，R4-3 选项①）**；**周编号连续化，补上 02/15–02/19（R4-4），M4 提前至 2027-04-23**；可砍规则改为按时间序（R4-5）；R4-6~12 收尾项进 WBS。总周期 **22 人周**不变（W12 为春节缓冲周）。
> v0.4 变更：补 WAL 恢复水位与快照语义；向量化移至 M4；Pebble dev-only oracle；总周期 18 → 22 人周。
> 估算基准：**1 名工程师全职**；多人或兼职可按比例折算。

## 1. 里程碑总览

| 里程碑 | 目标 | 预计完成 | 验收标准（DoD） |
|---|---|---|---|
| **M0** 脚手架 | 工程骨架 + mini-LSM 设计定稿 + WAL 原型 | 2026-11-27（W1 末） | `mini-crdb start` 能启动空服务；LSM 设计文档（WAL 段格式与**取值规则**/恢复水位/快照语义/并发模型/裁剪清单）定稿；WAL 段 append/replay 原型通过 |
| **M1** KV 层 | mini-LSM + MVCC + 简化事务（Step A）可用 | 2027-01-01（W6 末，当周含元旦 4 个工作日即缓冲；验收若滑最多吃掉 W7 并顺延 M2） | mini-LSM 完整（WAL 段水位/memtable 无锁跳表/SST/归并迭代器/snapshot（注册即 pin）/compaction/version set）；**model-based + Pebble oracle 测试通过（-race）**；**水位三测试 + 取值规则不变量测试通过**；**snapshot 语义三测试通过（含 10k autocommit 无 freeze）**；**长扫描不阻塞 commit（p99 ≤ 2× 基线）**；编码 golden 对拍通过；时钟回拨单测通过；事务读写/回滚/SI 正确；`kill -9` 重启已 ack 数据不丢且 `next_ts > last_ts`；活跃读者注册表 + GC 接口（no-op）就位；`format-version` 校验生效；kv0/kv95 基线数据 |
| **M2** SQL CRUD | REPL 跑通建表与增删改查 | 2027-01-29（W10 末） | `mini-crdb sql` 完成 CREATE/INSERT/SELECT/UPDATE/DELETE/DROP；≥100 条 sqllogic 用例通过 |
| **M3** 功能完整 | 二级索引（含 UNIQUE/回填）、聚合、显式事务 | 2027-03-05（W15 末） | 二级索引查询/回表正确；UNIQUE 校验正确；IndexBackfill 可中断续跑；GROUP BY 聚合正确；显式事务回滚正确；kv0/kv95 对比报告 |
| **M4** v0.1.0 | Step B + GC 实现 + 向量化（P1 可砍）+ 发布 | 2027-04-23（W22 末） | intent 模型落地且锁等待超时生效；compaction 路径 MVCC GC（含活跃读保护 + **后台定期触发**）生效；DROP TABLE 后台删除作业可续跑；`vectorize=auto` 下 INT/FLOAT/BOOL 查询走向量化且双引擎差分测试通过；单二进制发布；文档齐全；**法务 checklist（含 pebble-free CI 断言记录）通过**；有余量时：psql 经 pgwire 连入 |

> **周编号规则（R4-4 修正）**：周编号连续——**Wn 起始日 = 2026-11-23 + (n−1)×7 天**，无跳号；W12（02/08–02/12）为春节缓冲周，产能打折计入缓冲。

## 2. 功能拆解（按优先级）

P0 = 必须（v0.1.0 交付），P1 = 重要（尽力交付），P2 = 可选（可砍）。

### 2.1 存储引擎：自研 mini-LSM

| 优先级 | 功能 |
|---|---|
| P0 | WAL 段：段头（magic+version）、append/replay、crc 校验、**尾部 torn write 截断 / 中间损坏拒绝启动**、单 record = 单 Batch（原子性） |
| P0 | **WAL 恢复水位与取值规则**：段号 = memtable 号；SST footer 记录来源 memtable 号；启动只重放 `段号 > maxFlushedMemNum`；**compaction 输出 memnum = max(输入)，maxFlushedMemNum 单调不减；重启 nextMemNum = max(所有 SST memnum, 所有 WAL 段号)+1，段号永不复用**；flush 后段回收（wal/ 有上界） |
| P0 | memtable：**LevelDB 式无锁跳表**（全局写锁保证单写者，读路径不持锁）；写满转 immutable |
| P0 | **写停顿**：immutable 队列上限 = 2，超限 commit 返回 `ErrWriteStall`（归 TxnRetryable 类） |
| P0 | SSTable：data block（前缀压缩 + restart）/ index block / **footer（smallest/largest、entry 数、来源 memtable 号、magic）** |
| P0 | 归并迭代器（min-heap，跨层同 key 取新）；**snapshot（"读者注册即 pin"，不冻结 memtable）** |
| P0 | compaction：L0 ≥ 阈值归并至 L1；同 key 去重；version set 原子切换 + 引用计数 |
| P0 | **并发模型**：单写者（全局写锁）/ 多读者（无锁）；`-race` 门禁 |
| P0 | **MVCC 感知比较器**（user key 升序 + 归一化版本降序），LSM 全局唯一排序依据 |
| P0 | **LSM model-based 对比测试** + **Pebble oracle（dev-only，CI 断言不进二进制）** |
| P0 | **活跃读者注册表**（"读者注册即 pin"；GC watermark = min(注册表最小 readTS, now−gc.ttl)） |
| P1 | **MVCC GC 实现**（compaction 归并路径按 watermark 回收，W18）+ **后台定期 compaction 触发**（低写入场景兜底） |
| P2 | bloom filter；block cache（小 LRU）；WAL group commit；L1 按 key 范围分片；多层 leveled；`mini-crdb debug compact` 手动命令 |

### 2.2 KV 层（MVCC 与事务）

| 优先级 | 功能 |
|---|---|
| P0 | MVCC key 编码（规范见 architecture §4.1；自研后缀编码 + golden 字节级对拍 + 表前缀断言 `EC 89`） |
| P0 | MVCCGet / MVCCPut / MVCCDelete / MVCCScan（SeekGE + 向前跳过 `ts>readTS` 算法） |
| P0 | 事务 Step A：写缓冲 + commit 原子落盘（Sync=true）+ SI（snapshot + readTS 过滤）+ 回滚 + OCC |
| P0 | 单节点 HLC + **`last_ts` 持久化**（与业务写同一 Batch）+ 启动 clamp（`--strict-clock` 可拒绝启动） |
| P0 | **事务错误契约**（WriteConflict / TxnAborted / TxnRetryable / ErrWriteStall→重试），Step A/B 一致 |
| P0 | **GC 接口定义**（M1 no-op 实现）+ `gc.ttl` 配置（默认 4h，对齐 CRDB 当前默认） |
| P0 | **format-version** 启动校验 |
| P0 | **可观测项**：txn 冲突/重试/write_stall 计数、WAL sync 延迟、LSM 状态、活跃读者数/watermark、`/debug/pprof` |
| P0 | user key 不含 `0x00` 断言 + fuzz round-trip |
| P1 | kv_bench：kv0/kv95 口径（M1 基线、M3 对比） |
| P1 | 事务 Step B：write intent（独立 lock 前缀）+ transaction record + intent resolve + **锁等待超时**（M4） |
| P1 | **ScanBatch 契约**（零拷贝、本批有效；向量化 vecTableReader 依赖，M4） |
| P2 | 一致性快照备份/恢复 |

### 2.3 SQL 层

| 优先级 | 功能 |
|---|---|
| P0 | catalog：精简 TableDescriptor（含 **descriptor version**）、系统表自举、描述符缓存（失配重试）、**tableID 与描述符同事务分配** |
| P0 | DDL：`CREATE TABLE`（含主键）；`DROP TABLE` = 描述符标记 dropped + **后台删除作业**（复用 backfill 框架，可续跑，W18） |
| P0 | DML：`INSERT`、`SELECT`（全表扫描、主键点查/前缀扫描、WHERE 过滤、LIMIT）、`UPDATE`、`DELETE` |
| P0 | 类型最小集：INT / FLOAT / STRING / BYTES / BOOL / NULL |
| P0 | 表达式求值：算术、比较、AND/OR/NOT、IS NULL（**三值逻辑**，与向量化逐位一致） |
| P0 | parser：**Apache-2.0 替代实现 + AST 适配层**（首选 auxten/postgresql-parser；W8 spike 定夺） |
| P0 | **行式火山执行器**：全部算子行式先行 |
| P0 | 内置 REPL：`mini-crdb sql` |
| P1 | 二级索引：`CREATE INDEX`、索引选择、回表；**UNIQUE 唯一性校验；IndexBackfill 可中断续跑** |
| P1 | 显式事务：`BEGIN` / `COMMIT` / `ROLLBACK`（自动重试仅识别错误契约） |
| P1 | 聚合：`COUNT/SUM/AVG/MIN/MAX` + `GROUP BY` / `HAVING`（先行式） |
| P1 | `ORDER BY`（内存排序）、更多类型（DECIMAL、TIMESTAMP） |
| P1 | **向量化执行引擎（M4，按时间序可砍）**：列式 batch（1024 行，池化 + Reset 复用）；实现顺序 **vecFilter/vecRender → vecTableReader（ScanBatch）→ vecHashAgg**（`--vec-mem-limit` 256MB，超限报错不 spill）；引擎选择规则（`vectorize=on|off|auto`，算子覆盖表见 architecture §4.6）；类型 v1 = INT/FLOAT/BOOL；**双引擎差分测试（含 NULL 专项）** |
| P2 | JOIN（hash join）、`EXPLAIN`、子查询 |
| P2 | 向量化 STRING 列；行/列混排桥接（row→batch adapter） |
| P2 | pgwire 服务端（兼容 psql 与语言驱动） |
| P2 | `SHOW TABLES` / 系统视图等运维便利 |

### 2.4 工程与工具链

| 优先级 | 功能 |
|---|---|
| P0 | cobra CLI（`start` / `sql` / `version`）、日志、配置（见 architecture §5.2） |
| P0 | Makefile：build / test / lint；golangci-lint；**pebble-free CI 断言** |
| P0 | sqllogic 风格测试 runner + 用例集 |
| P1 | 崩溃恢复测试脚本（kill -9 + `last_ts` 断言 + WAL 水位断言）；时钟回拨注入单测 |
| P1 | 并发正确性测试（N 并发事务随机读写 + SI 校验；`-race`） |
| P2 | metrics（prometheus endpoint）、pprof 之外的诊断页 |

## 3. 任务分解（WBS，按周）

> W1 自 2026-11-23（周一）起；**Wn 起始日 = 2026-11-23 + (n−1)×7 天**。
> "论文"列为该周实现内容的原理读物，读法见 [reading-list.md](reading-list.md)。

### 阶段一：mini-LSM 与 KV（W1–W6 → M1，W6 含元旦缓冲）

| 周 | 起止 | 任务 | 产出 | 论文 |
|---|---|---|---|---|
| W1 | 11/23–11/27 | go module 与目录骨架；cobra CLI；日志/配置；**mini-LSM 设计文档定稿**（WAL 段格式与**取值规则**、恢复水位、快照语义、并发模型、SST/footer、compaction 策略、裁剪清单）；**WAL 段原型**（append/replay/段头校验）；Makefile/CI | **M0** | [ARIES](https://web.stanford.edu/class/cs345d-01/rl/aries.pdf) |
| W2 | 11/30–12/04 | memtable（**无锁跳表**）+ 并发模型（单写者/原子切换）；WAL 恢复 + **水位方案 A 落地**（段号=memtable 号）；**写停顿策略**（队列上限 + `ErrWriteStall`）；put/get/delete | memtable+WAL 可用 | [Skip Lists](https://ftp.cs.umd.edu/pub/skipLists/skiplists.pdf) |
| W3 | 12/07–12/11 | SSTable（block/index/**footer 元数据**）+ flush + 段回收；启动目录重建 + 原子文件替换；`format-version`；**MVCC 编码（自研后缀 + golden 对拍 + 表前缀断言 `EC 89`）+ 比较器内建（R4-12 前移，与 LSM 无耦合）** | flush 链路通 + 编码对拍绿 | [Bigtable](https://static.googleusercontent.com/media/research.google.com/en//archive/bigtable-osdi06.pdf) |
| W4 | 12/14–12/18 | 归并迭代器 + **snapshot（注册即 pin，不冻结）** + version set/refcount + compaction（L0→L1，输出 memnum 取值规则）+ crash recovery；**model-based 测试骨架 + Pebble oracle（dev-only）接入**；**checkpoint：LSM 未过 model/oracle → 砍向量化** | mini-LSM 完整 | [LSM-tree](https://www.cs.umb.edu/~poneil/lsmtree.pdf)、[LSM Survey](https://arxiv.org/abs/1812.07527) |
| W5 | 12/21–12/25 | MVCC 读写路径；**水位三测试 + 取值规则不变量测试 + snapshot 语义三测试 + 长扫描不阻塞 commit 回归**；model/oracle 测试主体 | MVCC 可用 | [Berenson SI](https://www.microsoft.com/en-us/research/publication/a-critique-of-ansi-sql-isolation-levels/)、[MVCC 评测](https://www.vldb.org/pvldb/vol10/p781-Wu.pdf) |
| W6 | 12/28–01/01（元旦缓冲） | `pkg/kv/txn`：Step A 事务（写缓冲 + SI + OCC）+ **错误契约（含 ErrWriteStall）**；HLC + **`last_ts` 持久化** + 启动 clamp；**活跃读者注册表（注册即 pin）**；GC 接口 no-op；可观测项；时钟回拨单测；kv0/kv95 基线 | **M1** | [Lamport](https://amturing.acm.org/p558-lamport.pdf)、[HLC](https://www.cse.buffalo.edu/tech-reports/2014-04.pdf) |

### 阶段二：SQL 层（W7–W10 → M2）

| 周 | 起止 | 任务 | 产出 | 论文 |
|---|---|---|---|---|
| W7 | 01/04–01/08 | `pkg/catalog`：精简描述符（含 version）、系统表自举、缓存（失配重试）、**ID 与描述符同事务分配**；表数据 key 布局（rowenc 简版） | catalog 单测全绿 | — |
| W8 | 01/11–01/15 | **parser spike（1 天出结论）**：候选 auxten/postgresql-parser（Apache-2.0）vs 备选，量化语法覆盖（P0 语法子集）/依赖数/二进制体积/适配成本；AST 适配层；`pkg/sql/sem` 类型系统与表达式求值（**三值逻辑**） | parser 决策落地、表达式单测 | — |
| W9 | 01/18–01/22 | planner 骨架：scan/filter/render/insert/update/delete/createTable/dropTable；行式 executor 火山框架 | 计划构建单测 | [Volcano](https://dl.acm.org/doi/10.1109/69.273032) |
| W10 | 01/25–01/29 | executor 接通 KV Txn；REPL（`mini-crdb sql`）；sqllogic runner + 首批 100 用例 | **M2**：CRUD 全链路跑通 | — |

### 阶段三：功能完整（W11–W15 → M3，W12 为春节缓冲）

| 周 | 起止 | 任务 | 产出 | 论文 |
|---|---|---|---|---|
| W11 | 02/01–02/05 | 二级索引：编码、`CREATE INDEX`（空表）、写入维护；**UNIQUE 唯一性校验（先读后写）** | 索引写入/唯一性测试 | — |
| W12 | 02/08–02/12 | （春节缓冲）**IndexBackfill 作业（分批扫描 + 进度 meta key + 可中断续跑）** | — | [F1 schema change](https://www.vldb.org/pvldb/vol6/p1045-rae.pdf)（选读） |
| W13 | 02/15–02/19 | 索引选择与回表；`ORDER BY` / `LIMIT` 完善；显式事务 BEGIN/COMMIT/ROLLBACK（自动重试仅识别错误契约） | 索引查询/事务用例通过 | [Selinger](https://dl.acm.org/doi/10.1145/582095.582099)（选读） |
| W14 | 02/22–02/26 | 行式聚合：COUNT/SUM/AVG/MIN/MAX + GROUP BY / HAVING（hash aggregate）；sqllogic 用例扩充至 300+ | 聚合用例通过 | — |
| W15 | 03/01–03/05 | 聚合收尾 + ycsb-like benchmark + **kv0/kv95 对比报告** + 缓冲 | **M3** | [YCSB](https://dl.acm.org/doi/10.1145/1807128.1807152)（选读） |

### 阶段四：Step B、GC、向量化与发布（W16–W22 → M4）

| 周 | 起止 | 任务 | 产出 | 论文 |
|---|---|---|---|---|
| W16 | 03/08–03/12 | **事务 Step B**：write intent（独立 lock 前缀）+ transaction record + intent resolve | Step B 单测 | [CockroachDB](https://dl.acm.org/doi/10.1145/3318464.3386134)、[Percolator](https://research.google/pubs/pub36726/) |
| W17 | 03/15–03/19 | **Step B 收尾：读遇 intent 处理 + 锁等待超时**；intent 存活数指标 | Step B 集成测试通过 | [Spanner](https://static.googleusercontent.com/media/research.google.com/en//archive/spanner-osdi2012.pdf) |
| W18 | 03/22–03/26 | **MVCC GC 实现**（compaction 归并路径按 watermark 回收，含活跃读保护）+ **后台定期 compaction 触发**；**DROP TABLE 后台删除作业**（复用 backfill 框架）；**W18 末检查点：Step B/GC 未收口 → 跳过 W19–W20 向量化（R4-5）** | GC/删除作业测试 | [MVCC 评测](https://www.vldb.org/pvldb/vol10/p781-Wu.pdf)（GC 维度） |
| W19 | 03/29–04/02 | **向量化（按实现顺序）：`pkg/sql/col` 列式 batch（池化 + Reset）→ vecFilter / vecRender → `ScanBatch` 契约 → vecTableReader** | 向量化 filter/render/scan 单测 | [MonetDB/X100](http://cidrdb.org/cidr2005/papers/P19.pdf) |
| W20 | 04/05–04/09 | **vecHashAgg（`--vec-mem-limit`）+ 引擎选择（`vectorize=auto`）+ NULL 三值逻辑对齐 + 双引擎差分测试** | 差分测试通过 | [MonetDB/X100](http://cidrdb.org/cidr2005/papers/P19.pdf)（续） |
| W21 | 04/12–04/16 | 性能调优（WAL group commit、可选 block cache）；稳定性回归；**有余量时**：pgwire 最小子集 / JOIN | benchmark 报告 | — |
| W22 | 04/19–04/23 | 文档定稿（README、demo 指南、设计文档）；打包发布脚本；**法务 checklist（NOTICE、BSL Change Date、pebble-free CI 断言与 nm 检查记录）**；v0.1.0 tag | **M4**：v0.1.0 发布 | — |

**M4 可砍规则（按时间序，R4-5）**：W18 末若 Step B/GC 未收口 → 直接跳过 W19–W20 向量化；W21 的 pgwire/JOIN 只在有余量时做。

## 4. 排期汇总

| 阶段 | 周次 | 日期区间 | 里程碑 |
|---|---|---|---|
| mini-LSM + KV 层 | W1–W6 | 2026-11-23 ~ 2027-01-01（W6 含元旦缓冲） | M0 / M1 |
| SQL CRUD | W7–W10 | 2027-01-04 ~ 2027-01-29 | M2 |
| 功能完整 | W11–W15 | 2027-02-01 ~ 2027-03-05（W12 春节缓冲） | M3 |
| Step B + GC + 向量化 + 发布 | W16–W22 | 2027-03-08 ~ 2027-04-23 | M4（v0.1.0） |

**总计 22 人周（22 个连续自然周，其中 W12 春节缓冲产能打折），约 5 个月（1 人全职）。**

## 5. 性能验收口径（R-3）

- 口径对齐 CRDB 官方 kv 负载：**kv0 = 100% 写，kv95 = 95% 读 / 5% 写**；指标：ops/sec、p50/p99 延迟；固定 value 大小（64B / 1KB 两档）与并发度（8/32 两档）。
- M1 出基线数据并归档（`docs/bench/`）；M3 出与 M1 的对比报告，回归 >20% 需分析归因。
- 存储为教学实现，吞吐/延迟显著低于 Pebble 属预期；**仅做纵向对比**，不与 CRDB/Pebble 横向对比；报告必须标注**教学数据集上限 ≤ 1–2GB**（compaction 写放大限制）。

## 6. 依赖与关键路径

```
mini-LSM(WAL段水位→memtable→SST→归并/snapshot/compaction) → MVCC → Txn(Step A) → catalog → parser spike/适配 → planner/行式 exec → REPL(M2)
                                                              ↘ 索引(+UNIQUE/回填) → 事务/聚合 → bench(M3) → Step B → GC/DROP删除 → 向量化 → 调优/发布(M4)
```

- 关键路径最大不确定项：**自研 LSM 正确性与工作量**——W4 末 checkpoint 写死：**LSM 未通过 model-based/oracle 测试则砍向量化（M4 P1）**，观测项与 bench 顺延，**不牺牲正确性测试**。
- 第二不确定项：**parser 选型**（W8 spike 量化后 1 天内定夺）。
- 向量化风险由"M4 P1 + 按时间序可砍规则 + 整体回退行式"的降级策略对冲。
- MVCC/事务风险已用 Step A/B 拆解对冲（Step B 在 M4，不阻塞 SQL 功能交付）。

## 7. 变更管理

- 每个里程碑结束做一次回顾，更新本文件排期与实际消耗。
- 范围变更原则：P2 可随时砍；P1 砍单需记录原因（M4 按时间序砍单规则见 §3）；P0 不可砍，若延期优先压缩阶段四的可选项。

### 实际进度记录

| 周 | 计划窗口 | 实际 | 偏差处置 |
|---|---|---|---|
| W1 | 11/23–11/27 | 11/19 完成 M0（`a77a303`）；两轮代码评审修复至 11/27（`51e2116` / `c6fdb8d`） | 无偏差 |
| W2 | 11/30–12/04 | 12/10 计划评审（docs/code-review-W2-plan-2026-12-10.md）后开工 | 滑期约 1 周：M1 目标不变，由 W6 元旦缓冲吸收；W2 结束未收口则按本节规则记录并顺延 M2 |
