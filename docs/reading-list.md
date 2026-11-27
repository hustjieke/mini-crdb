# mini-crdb 论文阅读清单

> 版本：v1.0　日期：2026-11-27
> 配套文档：[roadmap.md](roadmap.md)（每周任务已挂对应论文链接）
> 用法：每个实现阶段动手前先读"必读"（1–2 篇），"选读"按需；"对照简化"说明 mini-crdb 相对论文裁剪了什么，带着问题读。
> 本文只收录存储引擎与 SQL 层（本项目范围）；Raft/分布式共识不在单机版范围内。

## 按周速查

| 周 | 主题 | 必读 |
|---|---|---|
| W1 | WAL / 崩溃恢复 | ARIES |
| W2 | memtable 跳表 | Skip Lists |
| W3 | SSTable 格式 | Bigtable |
| W4 | 归并迭代器 / compaction | LSM-tree + LSM Survey |
| W5 | MVCC 读写路径 | Berenson SI + MVCC 评测 |
| W6 | 事务 Step A + HLC | Lamport + HLC |
| W9 | planner / 火山执行器 | Volcano |
| W12 | 后台回填作业 | F1 schema change（选读） |
| W13 | 索引选择 | Selinger（选读） |
| W15 | benchmark | YCSB（选读） |
| W16–W17 | 事务 Step B（intents） | CockroachDB + Spanner |
| W18 | MVCC GC | MVCC 评测（GC 维度） |
| W19–W20 | 向量化执行 | MonetDB/X100 |

## 0. 总览（动手前）

- **[Architecture of a Database System](https://db.cs.berkeley.edu/papers/fntdb07-architecture.pdf)** — Hellerstein, Stonebraker, Hamilton, 2007。数据库系统全景图：先建立"存储引擎 / 事务 / 执行器 / 优化器"的分层概念，后面每篇论文都能对号入座。

## 1. WAL 与崩溃恢复（W1）

- **必读：[ARIES: A Transaction Recovery Method Supporting Fine-Granularity Locking and Partial Rollbacks Using Write-Ahead Logging](https://web.stanford.edu/class/cs345d-01/rl/aries.pdf)** — Mohan et al., TODS 1992。WAL 奠基论文。重点读 §2–4：WAL 协议（日志先于数据落盘）、steal / no-force 缓冲策略、恢复三阶段（analysis / redo / undo）。
- **对照简化**：mini-LSM 的 WAL 是 ARIES 的极简子集——**redo-only**。memtable 不落盘所以不需要 undo；SST 原子 rename 所以不需要 page LSN；单写者所以不需要 CLR。读完理解我们省掉了什么机制、以及省掉了什么能力。

## 2. memtable 跳表（W2）

- **必读：[Skip Lists: A Probabilistic Alternative to Balanced Trees](https://ftp.cs.umd.edu/pub/skipLists/skiplists.pdf)** — Pugh, 1990。半小时能读完。重点：随机层高如何等效平衡树、为什么插入不需要旋转/重平衡——这正是它适合"单写多读"并发的原因。
- 选读：Herlihy & Shavit《The Art of Multiprocessor Programming》第 14 章（lazy skip list）——了解支持多写者的代价。工程对照：LevelDB `db/skiplist.h` 注释。
- **对照简化**：全局写锁保证单写者，读路径无锁（LevelDB 同款）；不需要 lazy deletion / 标记位。

## 3. SSTable 格式（W3）

- **必读：[Bigtable: A Distributed Storage System for Structured Data](https://static.googleusercontent.com/media/research.google.com/en//archive/bigtable-osdi06.pdf)** — Chang et al., OSDI 2006。SSTable 概念源头，重点读 §5.3——LevelDB/RocksDB/Pebble 的 block+index+footer 结构都从这里演化。
- 实操对照：LevelDB `doc/table_format.md`（我们 lsm-design.md §6.2 是它的教学简化版）。
- **对照简化**：无压缩、无 filter block（P2 可选）；footer 多了来源 memtable 号（恢复水位用）。

## 4. LSM 归并与 compaction（W4）

- **必读：[The Log-Structured Merge-Tree (LSM-tree)](https://www.cs.umb.edu/~poneil/lsmtree.pdf)** — O'Neil et al., Acta Informatica 1996。原始论文，重点读 C0/C1 组件与 rolling merge 思想；后面的 size ratio 数学推导可略读。
- **必读：[LSM-based Storage Techniques: A Survey](https://link.springer.com/article/10.1007/s00778-019-00555-y)** — Luo & Carey, VLDB Journal 2020（[arXiv 免费版](https://arxiv.org/abs/1812.07527)）。现代 LSM 设计空间完整地图：leveling vs tiering、读/写/空间放大权衡。
- 选读：[Monkey: Optimal Navigable Key-Value Store](https://dl.acm.org/doi/10.1145/3035918.3064054)（Dayan et al., SIGMOD 2017；bloom filter 预算分配——对应我们 P2 的 bloom 计划）；[WiscKey](https://www.usenix.org/system/files/conference/fast16/fast16-papers-lu.pdf)（FAST 2016；KV 分离——读完理解为什么我们**不做**）；bLSM（Sears & Ramakrishnan, SIGMOD 2012）。
- **对照简化**：我们的"全量重写 L1"是最朴素的 leveling——读放大最优、写放大最差，教学数据集（≤1–2GB）下可接受。

## 5. MVCC 与快照读（W5）

- **必读：Multiversion Concurrency Control—Theory and Algorithms** — Bernstein & Goodman, TODS 1983。MVCC 理论源头（多版本 + 时间戳排序的串行化证明）。无免费官方链接，按标题搜。
- **必读：[A Critique of ANSI SQL Isolation Levels](https://www.microsoft.com/en-us/research/publication/a-critique-of-ansi-sql-isolation-levels/)** — Berenson et al., SIGMOD 1995。Snapshot Isolation 的精确定义——我们的 readTS 快照读就是 SI。
- **必读：[An Empirical Evaluation of In-Memory Multi-Version Concurrency Control](https://www.vldb.org/pvldb/vol10/p781-Wu.pdf)** — Wu et al., VLDB 2017。CMU 的 MVCC 设计空间综述：版本存储布局、版本链、GC、索引四个维度。直接指导 W18 的 watermark GC（文中的 time-based GC）。
- 选读：Böttcher et al., Scalable Garbage Collection for In-Memory MVCC Systems, VLDB 2019（按标题搜）。
- **对照简化**：版本内联在 LSM key 后缀（不归并版本链）；单版本排序"最新在前"。

## 6. 时钟与事务

### 6.1 HLC（W6）

- **必读：[Time, Clocks, and the Ordering of Events in a Distributed System](https://amturing.acm.org/p558-lamport.pdf)** — Lamport, 1978。逻辑时钟原点。
- **必读：Logical Physical Clocks and Consistent Snapshots in Globally Distributed Databases** — Kulkarni et al., 2014（[Buffalo 技术报告版](https://www.cse.buffalo.edu/tech-reports/2014-04.pdf)）。HLC 原始论文，我们 `last_ts` 持久化 + 启动 clamp 的直接依据。
- **对照简化**：单机场景用 HLC 而非 Spanner TrueTime——读 Spanner 论文时对照理解两者的不确定性区间差异。

### 6.2 事务（W16–W17，Step B）

- **必读：[CockroachDB: The Resilient Geo-Distributed SQL Database](https://dl.acm.org/doi/10.1145/3318464.3386134)** — Taft et al., SIGMOD 2020。本项目"主论文"，重点读 §3–4：事务模型、write intents、parallel commit、1PC 优化（Cockroach Labs 官网有免费 PDF）。
- **必读：[Spanner: Google's Globally-Distributed Database](https://static.googleusercontent.com/media/research.google.com/en//archive/spanner-osdi2012.pdf)** — OSDI 2012。时间戳排序事务的工业范本。
- 选读：[Large-scale Incremental Processing (Percolator)](https://research.google/pubs/pub36726/)（OSDI 2010；intent 与提交点分离，和我们的 intent 解析是近亲）；[Silo](https://people.csail.mit.edu/stephentu/papers/silo.pdf)（SOSP 2013；OCC 对照）；[Serializable Isolation for Snapshot Databases](https://dl.acm.org/doi/10.1145/1376616.1376690)（Cahill et al., SIGMOD 2008；SSI——对照理解 CockroachDB 为什么选时间戳排序而不是 SSI）。
- **对照简化**：Step A（M1，写缓冲 + OCC）没有 intent，是 Percolator/CockroachDB 模型去掉并发写冲突检测的极简版；Step B（M4）才补回 intent。

## 7. SQL 层

### 7.1 执行器（W9–W10 行式、W19–W20 向量化）

- **必读：Volcano—An Extensible and Parallel Query Evaluation System** — Graefe, IEEE TKDE 1994（[DOI](https://dl.acm.org/doi/10.1109/69.273032)）。火山/迭代器模型，行式执行器的模板：open/next/close 三件套。
- **必读：[MonetDB/X100: Hyper-Pipelining Query Execution](http://cidrdb.org/cidr2005/papers/P19.pdf)** — Boncz et al., CIDR 2005。向量化执行奠基论文：为什么按列批处理能快 10–100×（CPU cache、SIMD、解释开销摊薄）。CockroachDB 的向量化引擎就是这条路线。
- 选读：[Efficiently Compiling Efficient Query Plans for Modern Hardware](https://www.vldb.org/pvldb/vol4/p539-neumann.pdf)（Neumann, VLDB 2011；编译执行，对照向量化路线的另一极）；The Cascades Framework for Query Optimization（Graefe, 1995；CockroachDB 的 opt 包基于它，按标题搜）。

### 7.2 索引选择与代价优化（W13）

- 选读：[Access Path Selection in a Relational Database Management System](https://dl.acm.org/doi/10.1145/582095.582099) — Selinger et al., SIGMOD 1979。代价优化起点（我们做规则选择，读它理解"规则是代价模型的特例"）。

### 7.3 schema 变更与后台回填（W12、W18）

- 选读：[Online, Asynchronous Schema Change in F2](https://www.vldb.org/pvldb/vol6/p1045-rae.pdf) — VLDB 2013。在线 schema 变更与分批回填的经典设计——IndexBackfill 可中断续跑、DROP TABLE 后台删除作业的思想来源。

### 7.4 Benchmark（W15）

- 选读：[Benchmarking Cloud Serving Systems with YCSB](https://dl.acm.org/doi/10.1145/1807128.1807152) — Cooper et al., SoCC 2010。kv0/kv95 口径的来源。

## 8. 汇总资源

- [pingcap/awesome-database-learning](https://github.com/pingcap/awesome-database-learning)：按主题整理的论文/资料清单，可作本文扩展。
- [CMU 15-445](https://15445.courses.cs.cmu.edu/)：Andy Pavlo 主讲，每个主题配套 lecture 视频。
- LevelDB 源码 `doc/`（log_format.md / table_format.md）与 `db/skiplist.h`：最贴近实现的工程读物。
- CockroachDB 官方设计文档与博客（parallel commit、向量化的实现细节）。
