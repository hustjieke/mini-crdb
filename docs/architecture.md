# mini-crdb 架构设计文档

> 版本：v0.5　日期：2026-11-18
> 配套文档：[roadmap.md](roadmap.md)（功能拆解 / 任务分解 / 排期）、[review-2026-11-18.md](review-2026-11-18.md)（评审意见与处理状态）
> v0.5 变更（按第四轮评审 §9）：写死**水位取值规则**（compaction 输出继承 `max(输入 memnum)`、重启 `nextMemNum` 恢复、段号永不复用，P1-R4-1）；memtable 改 **LevelDB 式无锁跳表**（P1-R4-2）；snapshot 与活跃读者注册表**合并为"读者注册即 pin"**（R4-8）；新增写停顿策略（R4-7）与后台定期 compaction 触发（R4-6）；修正 ScanBatch 内存语义措辞（R4-9）；向量化实现顺序与按时间序的可砍规则（R4-10/R4-5）；Pebble-free 的 CI 断言（R4-11）；排期口径修正（R4-3/R4-4，见 roadmap）。
> v0.4 变更：补 WAL 恢复水位与快照语义；LSM-3~9、VEC-1~4；Pebble dev-only oracle；22 人周。
> v0.3 变更：存储层自研 mini-LSM；新增向量化执行引擎。
>
> 取证基线：本机 `~/go/src/github.com/cockroachdb/cockroach`（`v26.2.5-18-gb6af7649748`）。文中 `文件:行` 均可在该 checkout 内复核。

## 1. 目标与非目标

### 1.1 目标

基于 CockroachDB 的代码与设计，实现一个**单机版**的 mini-cockroach（学习导向）：

1. **阶段一（KV）**：实现带 MVCC 与事务能力的单机 KV 存储——**存储引擎为自研最小化 LSM（mini-LSM），不复用 Pebble**（Pebble 仅作 dev-only 测试 oracle，见 §7）。
2. **阶段二（SQL）**：在 KV 之上实现 SQL 层（parser → planner → executor），key 布局对齐 CockroachDB；**执行器同时支持行式火山模型与向量化执行引擎**（向量化在 M4，见 §4.6）。
3. **最终交付**：编译为单一二进制 `mini-crdb`，`mini-crdb start` 启动服务，内置 SQL REPL（`mini-crdb sql`）完成建表、增删改查。

### 1.2 非目标（明确不做）

- 分布式：无多节点、无 Range 分裂/合并、无 MultiRaft 复制、无分布式事务协调（key 布局与接口设计**保留扩展位**）。
- **不追求 Pebble 级性能与特性完备**：mini-LSM 以教学正确性为先，明确裁剪（§4.1 裁剪清单）；**教学数据集上限 ≤ 1–2GB**（§4.1 写放大说明）。
- CBO 优化器：不移植 `pkg/sql/opt`，使用手写 rule-based planner。
- DistSQL 分布式执行：所有执行都是本地模型。
- 完整 PostgreSQL 兼容：只实现常用子集（见 roadmap 功能清单）。
- **不承诺可串行化**：对外隔离级别为 Snapshot Isolation（见 §1.4）。

### 1.3 设计原则

- **最大化复用 CockroachDB 代码与设计**：能直接依赖的直接依赖；不能依赖的按"裁剪拷贝 → 参考重写"降级，重写时保持与 CRDB 同构。**许可约束**：拷贝源码仅限 ≤ v24.1.0（BSL），详见 §3。
- **分层清晰**：SQL 层只依赖 KV 层的 Txn 接口，KV 层只依赖 Engine 接口（由 mini-LSM 实现），存储引擎可整体替换（未来想换回 Pebble 只动 `pkg/lsm` 一层）。
- **小步可验证**：每个里程碑都有可运行的交付物和验收标准（DoD）。

### 1.4 隔离级别与一致性承诺

- 对外承诺 **Snapshot Isolation（SI）**：事务在开始时获得一致性读快照；写写冲突以"先提交者胜"，后到者收到 `WriteConflict`。
- **接受 write skew，不承诺 SERIALIZABLE**。CRDB 默认的 SERIALIZABLE 依赖 commit 时的 read refresh / WriteTooOld 等机制，mini-crdb 不实现；Step B（intent 模型）落地后隔离级别仍是 SI。
- 若未来需要 SSI，单列 P2 里程碑，不在 v0.1.0 范围。

## 2. 总体架构

```
┌──────────────────────────────────────────────────────────┐
│ 客户端层                                                  │
│   mini-crdb sql（内置 REPL）   psql/驱动（可选 pgwire）    │
├──────────────────────────────────────────────────────────┤
│ SQL 层 (pkg/sql)                                          │
│   parser(适配层, Apache-2.0 实现) → planner(规则)          │
│   executor: 行式火山 (pkg/sql/executor)                    │
│           + 向量化 (pkg/sql/col + pkg/sql/vecexec)（M4）   │
│   catalog：表描述符读写 + 内存缓存（descriptor version）    │
├──────────────────────────────────────────────────────────┤
│ 事务 KV 层 (pkg/kv)                                       │
│   Txn API: Get/Put/Del/Scan/ScanBatch + 事务控制          │
│   MVCC: 多版本读写、可见性判定（Step B: write intent）      │
├──────────────────────────────────────────────────────────┤
│ 存储引擎层 (pkg/lsm) —— 自研最小化 LSM                     │
│   WAL(段) / memtable(无锁跳表) / SSTable / 归并迭代器 /    │
│   snapshot(注册即 pin) / compaction / version set         │
│   MVCC 感知比较器内建（user key 升序 + 版本降序）           │
└──────────────────────────────────────────────────────────┘
```

与 CockroachDB 分层对照：

| CockroachDB | mini-crdb | 差异 |
|---|---|---|
| SQL（parser/opt/exec/colexec 基础设施） | `pkg/sql` | 去 CBO/DistSQL，planner 手写；保留行式+向量化双引擎 |
| kv（分布式事务 client） | `pkg/kv/txn` | 无 DistSender，直接调本地 MVCC |
| storage（MultiRaft + MVCC） | `pkg/kv/mvcc` | 单 Range、无 Raft |
| Pebble | **`pkg/lsm`（自研 mini-LSM）** | 参考 Pebble/LevelDB 设计重写（只读参考）；Pebble 仅 dev-only 测试 oracle |

## 3. CockroachDB 代码复用策略（含许可证约束）

### 3.1 许可证事实（本机 checkout 复核）

| 版本区间 | LICENSE | 对本项目的可用性 |
|---|---|---|
| ≤ v24.1.0（如 `v24.1.0`） | BSL 1.1 | 允许拷贝、修改、再分发与非生产使用；Change Date 后按 Change License（Apache-2.0）转换——**以该 tag 的 LICENSE 正文为准逐条核对** |
| ≥ v24.3.0（含当前 `v26.2.5`） | CockroachDB Software License（CSL） | **只读参考**：阅读源码、设计对照、"参考重写"均可；**不拷贝源码进本仓库** |
| pebble（任意版本） | BSD-3 | **运行时不再依赖**；仅 (a) 只读参考其设计，(b) `_test.go` 中作测试 oracle（dev-only，见 §7，CI 断言保证不进二进制） |

复核命令：

```bash
git -C ~/go/src/github.com/cockroachdb/cockroach show v24.1.0:LICENSE | head -1   # BSL
git -C ~/go/src/github.com/cockroachdb/cockroach show v26.2.5:LICENSE | head -1   # CockroachDB Software License
```

### 3.2 复用方式一览（按"直接依赖 > 裁剪拷贝(≤v24.1.0) > 参考重写 > 自研"优先级）

| CockroachDB 代码 | 复用方式 | 说明 |
|---|---|---|
| `github.com/cockroachdb/pebble` | **运行时不用**；设计只读参考 + **dev-only 测试 oracle** | 存储引擎自研 mini-LSM（§4.1）；oracle 与 CI 断言见 §7 |
| `pebble/cockroachkvs`（比较器） | **参考重写** | 其排序语义（user key 升序 + 归一化版本降序）在 mini-LSM 比较器中自研实现，见 §4.1 |
| MVCC 时间戳后缀编码 | **按规范自研（~20 行）+ 字节级对拍** | 规范见 §4.1；`pkg/storage/mvccencoding/*` 为 2025 CSL 代码，**不拷贝** |
| `pkg/util/encoding` | 裁剪拷贝（≤v24.1.0） | key 编码原语（`EncodeUvarintAscending` 等），保留版权声明 |
| `pkg/keys` | 参考重写 | 只保留单机所需前缀，见 §4.4 对照表 |
| `pkg/roachpb` | 裁剪重写 | 精简 `Key/Value/Span/Transaction` |
| `pkg/util/hlc` | 简化重写 | 单节点 HLC + **持久化**（§4.3） |
| `pkg/storage`（mvcc*.go、pebble_mvcc_scanner.go） | **参考重写**（核心学习对象） | MVCC 读写路径、可见性判定、intent 处理对齐其实现 |
| `pkg/sql/parser` + `sem/tree` | **不直接依赖、不拷贝**（v24.3+ 为 CSL） | **Apache-2.0 替代实现**：首选 `github.com/auxten/postgresql-parser`；备选 pg_query_go（cgo）。经 AST 适配层隔离；W8 spike 量化定夺 |
| `pkg/sql/catalog/descpb` | 裁剪重写 | 精简版 `TableDescriptor` |
| `pkg/sql/rowenc` | 参考重写（简版） | 主键/二级索引 key 编解码 |
| `pkg/col/coldata`、`pkg/sql/colexec` | **参考重写（向量化学习对象）** | 列式 batch 与向量化算子设计对齐其实现，见 §4.6 |
| `pkg/sql/pgwire` | 参考重写（**可选里程碑**） | 最小 v3 协议子集 |
| `pkg/sql/opt`、`pkg/sql/distsql`、Raft 相关 | 不采用 | — |

### 3.3 合规待办

- 拷贝进 `third_party/` 的代码一律来自 ≤ v24.1.0（BSL），保留原始版权声明，附 `third_party/NOTICE`。
- v25/v26 代码只读参考，不进仓库。
- **golden 测试向量若由运行 CRDB（CSL）代码生成，仅限开发期生成**；生成工具与 CSL 源码/构建产物不进仓库，仓库只保留生成的字节向量（事实数据）。
- **对外发布前过法务**（roadmap W22 checklist）：核对第三方依赖许可证；**CI 断言 pebble 不进发布产物**（见 §7）；NOTICE 完整性、BSL Change Date 状态。

## 4. 核心模块设计

### 4.1 存储引擎：自研 mini-LSM（`pkg/lsm`）

#### 总体结构

```
写入 → WAL 段 N(append + fsync) → memtable N(无锁跳表) ──写满──→ immutable ──flush──→ L0 SSTable
        └ flush 成功(rename + fsync(dir))后，删除段号 ≤ N 的 WAL 段（恢复水位，见下）
读取 → memtable → immutable → L0(新→旧) → L1...（归并迭代器合并）
compaction：L0 ≥ 阈值（或后台定期触发）→ 归并为新 L1 SST（去重 + GC 钩子）→ version set 原子切换
```

#### 裁剪清单（相对 Pebble 明确不做）

- 压缩（block compression）、merge operator、range tombstone（DROP TABLE 用后台删除替代，见下）、column family、prefix seek/bloom、subcompaction、MANIFEST 版本化（用"目录扫描 + WAL 段水位"替代）。
- 可选（P2）：bloom filter、block cache（小 LRU）、WAL group commit、L1 按 key 范围分片、多层 leveled compaction、`mini-crdb debug compact` 手动命令。

#### MVCC key 编码与比较器

编码（与 CRDB 字节级对齐；证据：`pkg/storage/engine_key.go` 头部注释、`pkg/storage/mvccencoding/encode.go`、`pebble/cockroachkvs/cockroachkvs.go:285-296`）：

```
无时间戳 key = userKey || 0x00
版本化 key   = userKey || 0x00 || wall(8B, big-endian) || [logical(4B, big-endian)] || len(1B)
                                                          └ 仅 logical≠0 时存在 ┘
len = 后缀总长 = 0x09（无 logical）或 0x0d（有 logical）
```

- wall/logical 字节为**升序大端**，不自创编码；时间戳后缀编码自研约 20 行，字节级对拍测试见 §7。
- **比较器内建于 mini-LSM**，语义与 `cockroachkvs.Compare`（`cockroachkvs.go:313-342`）对齐：
  1. 先比较"user key + 0x00"部分（升序）；**空后缀（无时间戳）排在非空后缀之前**；
  2. 再比较版本：归一化（剥掉末尾 len 字节、忽略 synthetic bit、logical=0 的 12B 形式归一为 8B，对齐 `normalizeVersionForCompare`）后**反向比较**；
  3. 净效果：同一 user key 的版本按时间戳**降序**，最新版本排最前；排序 == 精确时间戳逆序。
- 该比较函数是 LSM 的唯一排序依据：memtable 跳表、SSTable 内 key 有序、归并迭代器、seek 全部共用它。

#### WAL：段格式与恢复水位（含 P1-R4-1 取值规则）

- **WAL 段与 memtable 一一对应**：段号 == memtable 序号（单调递增）；memtable 写满转 immutable 时开启新段。
- **段头**：`magic(4B) + format-version(2B)`；record = `len(4B) + crc32(4B) + payload`；**一个 Batch 序列化为一条 record**（原子性来源）。
- **损坏处理**：仅允许**最后一条 record** 损坏（正常 torn write）→ 截断并告警；**中间损坏 → 拒绝启动**。
- **恢复水位**：SST footer 记录"来源 memtable 号"；启动扫描 SST 得 `maxFlushedMemNum`，**只重放段号 > maxFlushedMemNum 的 WAL 段**（否则 meta 键会被旧值遮蔽回退；WAL 段也永不回收）。
- **取值规则（写死，两条任一写错都是"丢已 ack 数据"级别）**：
  1. **compaction 输出 SST 的 footer.memnum = `max(所有输入文件的 memnum)`**——保证 `maxFlushedMemNum` **单调不减**；若填新号（或 0），恢复时会跳过仍含未 flush 数据的活跃段。
  2. **重启后 `nextMemNum = max(所有现存 SST 的 memnum, 所有现存 WAL 段号) + 1`，段号永不复用**——若从 0 重新计数，新段会落在"已 flush"区间被恢复逻辑跳过。
- **段回收**：flush 成功（`rename` + `fsync(dir)`）后才允许删除段号 ≤ 该 SST 来源 memtable 号的 WAL 段；`wal/` 目录大小因此有上界。
- **崩溃窗口**：`rename`/`fsync(dir)` 之后、删 WAL 之前崩溃 → 重启后目录扫描能看到新 SST（`maxFlushedMemNum` 已含它），对应段被跳过；若 SST 未持久则段被重放。两态都正确，验收测试覆盖（§7）。

#### memtable 与并发模型（P1-R4-2 修正）

- **memtable：LevelDB 式无锁跳表**——全局写锁已保证**单写者**，写路径在随机层高上用原子指针（`atomic.Pointer`）插入，**读路径全程不持锁**（单写 + 多读无锁）。
  - 不用 `RWMutex` 的原因：全表扫描会长时间持 `RLock`，阻塞所有 commit（功能测试与 `-race` 都发现不了），是"长查询饿死写入"的典型事故；回归测试用"1M 行扫描期间 commit p99 ≤ 基线 2 倍"守住（§7）。
- **单写者**：commit 路径由全局写互斥锁串行化——序列化 batch → WAL append → fsync（Sync 时）→ memtable 插入。M1 全部在锁内完成（正确优先），WAL group commit 列 W21 性能项。
- **immutable 切换**：active 指针与 immutable 列表**原子切换**。
- **写停顿（R4-7）**：**immutable 队列上限 = 2**；flush 跟不上导致堆积超过上限时，commit 返回 `ErrWriteStall`（归 `TxnRetryable` 类，见 §4.3），防止 memtable 无界增长；flush 恢复后自动解除。
- **version set 与文件生命周期**：当前 SST 集合（层级视图）由 version set 持有，引用计数；reader 注册（见下）持有引用；compaction 产出新集合后原子切换，仅当引用计数归零才删除旧文件。
- **门禁**：`go test -race` 为 M1 必过项（无锁跳表的 atomic 同步边界会被 `-race` 正确识别）。

#### SSTable 格式与元数据

```
[data block]* → [index block] → [footer]
data block ：前缀压缩（restart interval = 16）+ restart 偏移数组
index block：每个 data block 的分隔 key → (offset, len)
footer     ：index block (offset, len) + smallest/largest key + entry 数
             + 来源 memtable 号 + magic(8B)
```

- smallest/largest：compaction 文件重叠判断、点查跳过文件。
- 来源 memtable 号：恢复水位（取值规则见上）。
- 文件命名 `L<level>-<filenum>.sst`；flush/compaction：写临时文件 → fsync → rename → fsync(dir) → version set 切换 → 删旧文件；启动时清理孤儿临时文件。

#### iterator 与 snapshot（P0-LSM-2 + R4-8 合并）

- **归并迭代器**：min-heap 合并 memtable / immutable / L0（新→旧）/ L1...；同一 encoded key 跨层重复取**更新层**。（不变量：同一 encoded key 不会被两个不同值重复写——Step A 每次 commit 分配的 HLC 唯一；Step B 的 intent 存独立 lock 前缀，MVCC 版本只在 resolve 时写一次——故"取新层"语义安全。）
- **snapshot 定义（修正）**：
  > snapshot = { 当前 SST 集合的引用 + 当前 memtable/immutable 的**只读引用（不冻结）** + `readTS` }
  - **snapshot 绝不冻结 memtable**——否则 autocommit 每条 SQL 冻结一次 → flush 风暴；回归测试用计数器断言（§7）。
  - **MVCC 键的隔离由 `readTS` 过滤保证**（snapshot 之后新提交的版本 ts 更大，被 `ts > readTS` 跳过），LSM 层无需 sequence number。
  - **无时间戳 meta 键不纳入事务快照**：`last_ts` 仅由时间戳分配器读写；`format-version` 启动时读一次；**catalog 描述符的并发一致性由 catalog 缓存层负责**——DDL 提交时递增 descriptor version，读侧失配即报错重试（不能静默），交互测试见 §7。
- **实现机制（R4-8 合并）："读者注册即 pin"**——活跃读者注册表是**唯一**一套机制：创建 snapshot（事务开始）时注册 `readTS`，同时把当前 SST 集合引用挂上；`Close`（事务结束）时注销并释放引用。
  - compaction 只删除**引用计数归零**的旧文件（文件级保护）；
  - GC watermark = `min(注册表最小 readTS, now − gc.ttl)`，无活跃读者时退化为 `now − gc.ttl`（版本级保护）；
  - 一套 refcount，一处注册点，避免"两套机制、忘了注册"的漏洞。
- 迭代区间 `[start, end)`；返回的 key/value 内存在下一次迭代调用后失效（需要则拷贝）。

#### flush、compaction 与恢复

- flush：immutable memtable 顺序写成 L0 SST（footer 带来源 memtable 号）；成功后删除对应 WAL 段（先 `fsync(dir)` 再删段）。**写停顿**：immutable 队列超过 2 个时 commit 返回 `ErrWriteStall`（见上）。
- compaction 触发（两种）：
  1. **L0 阈值**：L0 文件数 ≥ 4（可配）→ 全部归并为一个 L1 SST；
  2. **后台定期触发（R4-6）**：ticker 每 `--compact-check-interval`（默认 10m）检查一次，存在 L0 文件且有数据可能超过 `gc.ttl` 时触发——**避免低写入场景（教学 demo 常见）旧版本永不回收、磁盘只涨不降**。
- 归并时：同 key 去重（取新层）+ **MVCC GC 钩子**（watermark 规则见上）；输出文件 footer.memnum = `max(输入 memnum)`（取值规则）。
- **写放大说明**：该策略每次 compaction 重写整个 L1，写放大约 `L1 大小 / 16MB`；**教学数据集上限定为 ≤ 1–2GB**（写入 §5.1 与 bench 报告口径）；L1 按 key 范围分片列为 P2 演进。
- **恢复**：扫描目录（清理孤儿临时文件）→ 求 `maxFlushedMemNum` → **`nextMemNum = max(所有 SST memnum, 所有 WAL 段号) + 1`** → 校验并重放段号更大的 WAL（段头校验，尾部 torn write 截断，中间损坏拒绝启动）。

#### DROP TABLE（方案②）

- 不实现 range tombstone；`DROP TABLE` = 事务内将描述符标记为 `dropped` + 创建**后台删除作业**（复用 IndexBackfill 的分批框架：分批扫描表前缀删除，进度持久化在 meta key，可中断续跑），完成后删除描述符本身。
- tableID 不复用，旧前缀空间无冲突。

#### 读路径（MVCC 层使用该接口，对齐 `pebble_mvcc_scanner.go` 的 `get`/`getOne` 算法）

- `MVCCGet(key, readTS)`：`SeekGE(userKey + 0x00)` 落在该 key 的**最新版本**；若落点版本 `ts > readTS` 则向前迭代（朝更旧版本）跳过，第一个 `ts ≤ readTS` 的版本即可见值；tombstone 视为不存在。Step B 后落点遇 intent 走 §4.3 的事务状态判定。
- `MVCCScan(start, end, readTS)`：同理逐 key 处理，跳过不可见版本后跳到下一 user key。

#### 硬约束

- **user key 不得包含 `0x00`**（`0x00` 是时间戳哨兵）。由上层编码（`util/encoding` 的转义性质）保证；编码入口加断言；配 fuzz round-trip 测试（§7）。
- 后缀变长 → **不能用 `+0xff` 之类技巧界定 user key 边界**；范围上界用 `PrefixEnd`（末位非 0xff 字节进位）语义。
- meta（无时间戳）写路径断言 key 不含 `0x00`，且使用独立 local 前缀与版本化 key 隔离。

#### Engine 接口语义

| 接口 | 语义 |
|---|---|
| `NewBatch` | 写入缓冲；`Commit(sync bool)` 经单条 WAL record 原子落盘；提交后 batch 不可复用（除非 `Reset`）；iterator 不级联读 batch 未提交内容（读己之写只在事务层做） |
| `NewIterator` | 区间 `[start, end)`；使用方必须 `Close`；`SeekGE/SeekLT/Next/Prev`；key/value 内存下次迭代后失效 |
| `NewSnapshot` | 创建时刻的一致性只读视图（"读者注册即 pin"，**不冻结 memtable**）；使用方必须 `Close` |
| 持久性规则 | **事务 commit 必须 `Sync=true`**；仅索引回填/导入允许 `NoSync` + 收尾统一 `Sync` |

#### 代码量估算

| 模块 | 估算（行） |
|---|---|
| WAL（段格式/恢复/水位） | ~600 |
| memtable（无锁跳表） | ~500 |
| SSTable（block/index/footer/读写） | ~1200 |
| 归并迭代器 + snapshot/读者注册表 | ~500 |
| compaction + version set + GC 钩子 | ~800 |
| 测试（model-based / oracle / crash / -race） | ~2500 |
| 合计 | **~6k（含测试）**，上限预留 9k |

### 4.2 MVCC（`pkg/kv/mvcc`）

- `MVCCGet/MVCCPut/MVCCDelete/MVCCScan`：读写路径见 §4.1；Delete 写 tombstone。
- **ScanBatch（M4，向量化依赖）**：`ScanBatch(ctx, span, n) (kvs, err)`——一次最多 n 行，供 `vecTableReader` 使用；**返回内存为引擎内部缓冲，仅在本批有效（零拷贝）；需要跨批保留请拷贝**（R4-9 修正措辞）。
- 分两步落地（降低风险）：
  - **Step A（M1 交付）**：多版本读写 + 事务写缓冲（commit 时经单条 WAL record 原子落盘）；读侧用 LSM Snapshot（不冻结）+ `readTS` 过滤获得 SI；commit 做 OCC 校验（write set 内存在 `ts > txn.readTS` 的已提交版本 → `WriteConflict`）。
  - **Step B（M4 交付）**：对齐 cockroach 的 **write intent + transaction record** 模型：写操作先落 intent（**独立 lock 前缀**，对齐 CRDB lock table 思想；值携带 txnID 指针），commit 写 txn record(status=COMMITTED) 并 resolve intent（版本此刻才写入 MVCC 键空间）；读遇 intent 查 txn record 决定可见性/清理。死锁处理见 §4.3。
- **GC**：

  ```go
  type GCer interface {
      // GC 回收 span 内 watermark 之前的旧版本。实现挂在 LSM compaction 的
      // 归并路径上（§4.1）：仅丢弃 ts < watermark 的版本。
      GC(ctx context.Context, span roachpb.Span, watermark hlc.Timestamp) error
  }
  ```

  M1 交付接口 + no-op 实现 + 活跃读者注册表（§4.1）；W18 在 compaction 归并路径中实现。
  - `gc.ttl` 默认 **4h**（对齐 CRDB 当前默认：`pkg/config/zonepb/zone.go:259` `TTLSeconds: 4*60*60`）。
  - watermark = `min(注册表最小 readTS, now − gc.ttl)`。
  - 触发时机：L0 阈值 compaction 与**后台定期 compaction**（§4.1，R4-6）。

### 4.3 事务（`pkg/kv/txn`）

#### HLC 持久化（方案 A）

- 单节点 HLC：`now()` 物理时间 + 逻辑计数器。
- **`last_ts` 作为无时间戳 meta key 持久化**，与业务写入放在**同一个 Batch（单条 WAL record）** 提交；每次分配 commit ts 时更新。
- 启动时：`next_ts = max(now(), last_ts + 1)`（clamp，自愈）；**默认 clamp + 告警启动**；仅 `--strict-clock` 时在回拨超阈值（默认 500ms，对齐 CRDB max offset）拒绝启动。
- 验收测试：时钟回拨注入单测 + 崩溃恢复脚本断言 `next_ts > last_ts`（§7）。

#### 事务错误契约（M1 固定，Step A/B 一致）

| 错误 | 语义 | 调用方动作 |
|---|---|---|
| `WriteConflict` | 写写冲突，事务未提交 | 整体重试（新 readTS） |
| `TxnAborted` | 事务已被放弃（死锁牺牲者/锁等待超时/显式 abort） | 整体重试 |
| `TxnRetryable` | 可重试的瞬时错误 | 整体重试 |
| `ErrWriteStall`（R4-7） | LSM 写停顿（immutable 队列满），事务未提交；**归 `TxnRetryable` 类** | 退避后整体重试 |

SQL 层（M2 起）只依赖这几类错误做自动重试，不直接判断底层错误类型；Step A → Step B 迁移时错误语义不变。

#### 死锁处理

单机同样会死锁（`T1` 持 A 等 B，`T2` 持 B 等 A）。Step B 实现"遇 intent 等待"时必须配套：

- **首选（M4 实现）**：锁等待超时（`lock.wait_timeout`，默认 30s），超时 abort 等待方自身并返回 `TxnAborted`。
- **增强（后续）**：wait-for graph 环检测，abort 环中最年轻事务。

#### 提交路径

事务 commit = 写 `last_ts` + 写业务版本（Step A）/写 txn record + resolve intent（Step B），**同一 Batch（单条 WAL record），`Sync=true`**。

### 4.4 key 编码与系统布局（`pkg/keys`）

字节 → 含义对照（证据：`pkg/roachpb/data.go:49-73`、`pkg/keys/constants.go:18-26`、`pkg/keys/sql.go:195-205`、`pkg/util/encoding/encoding.go:156-157`）：

| 字节区间 | 含义（CRDB v26） | mini-crdb 采用 |
|---|---|---|
| `0x01`–`0x02` | local keyspace（range-local、非复制） | 采用：HLC `last_ts`、`format-version`、backfill/删除作业进度等 local meta |
| `0x02` | meta1 | 不采用（无 range 元数据），保留字节防冲突 |
| `0x03` | meta2 | 同上 |
| `0x04`–`0x05` | system keyspace | 采用：系统表数据 |
| `uvarint(tableID)`，首字节 ≥ `0x88`（`intZero=0x88`，小 ID 单字节） | **表数据前缀 = `EncodeUvarintAscending(tableID)`**（系统租户无 tenant 前缀） | 采用：`uvarint(tableID) || uvarint(indexID) || encoded(cols...)` |
| `0xFE` | tenant 前缀 | 不采用 |

- 列值编码用 `util/encoding` 的可比较编码（升序），保证 KV 字节序 == SQL 值序。编码保证 user key 不含 `0x00`（§4.1 不变量）。
- **二级索引**：`uvarint(tableID) || uvarint(indexID) || encoded(idxCols...) || encoded(pkCols...)`，值为空（回表）或 STORING 列。
- **唯一性与回填**：
  - `UNIQUE`：写路径"先读后写"——写入前在事务内读检查冲突键，冲突报唯一性错误；唯一性只在 SI 内成立（并发同值插入依赖事务层写写冲突兜底）。
  - `IndexBackfill` 作业：`CREATE INDEX` 对已有数据分批扫描主索引 + 批量写索引条目（允许 `NoSync` + 收尾 Sync）；进度记录在 meta key，可中断续跑；完成后索引状态置为 `public`。

### 4.5 catalog（`pkg/catalog`）

- 精简 `descpb.TableDescriptor`：ID/Name/Columns/PrimaryIndex/SecondaryIndexes/**Version**。
- 描述符存为系统表（自举：硬编码 descriptor/namespace 两张系统表的描述符）；`GetTableByName/GetTableByID` + 内存缓存。
- **描述符并发一致性（配合 §4.1 快照语义）**：描述符是无时间戳 meta 键，不纳入事务快照；DDL 提交时递增 descriptor version，缓存失配即报错重试（不能静默读到"计划用旧 schema、数据是新 schema"）。
- **tableID 分配原子性**：系统表固定 1..50；用户表 ID 从计数器 key 递增分配，**ID 分配与描述符写入在同一事务内完成**。
- **磁盘格式版本**：local meta key `format-version`（当前 = 1），首次启动写入，之后每次启动校验，**不匹配拒绝启动**；任何 key 布局、SSTable/WAL 格式或描述符结构变更必须递增并写迁移说明。

### 4.6 SQL 层（`pkg/sql`）

- **parser**：Apache-2.0 替代实现（首选 `auxten/postgresql-parser`），经 **AST 适配层**转为内部统一 AST，可替换；W8 spike 量化（语法覆盖/依赖数/二进制体积/适配成本）后定夺（roadmap）。
- **类型与表达式求值（`pkg/sql/sem` 最小集）**：INT / FLOAT / STRING / BYTES / BOOL / NULL（后续 DECIMAL、TIMESTAMP）；算术、比较、AND/OR/NOT、IS NULL；聚合函数白名单。
- **planner（手写规则）**：AST → `scan`（全表/主键前缀/点查）、`filter`、`render`、`insert/update/delete`、`createTable/dropTable`；规则：谓词下推到主键 span、LIMIT 下推、索引选择（M3）。
- **执行器（双引擎）**：

  **A. 行式火山（默认参照实现，`pkg/sql/executor`，M2 起）**：算子 `Init/Next/Close`，每次一行；`tableReader` 调 KV Txn；写算子调 Put/Del。全部算子先在行式落地。

  **B. 向量化执行（M4 交付，P1 可砍项；对齐 CRDB `pkg/col/coldata` + `pkg/sql/colexec`）**：
  - `pkg/sql/col`：列式 batch——容量 1024 行；`Vec` 按类型为定长数组（int64/float64/bool）+ null bitmap；STRING 用 offsets + flat bytes（v2）；**selection vector** 表示过滤后存活行下标。
  - `pkg/sql/vecexec`：向量化算子（覆盖表见下）。
  - **实现顺序（R4-10）**：先 `vecFilter`/`vecRender`（纯表达式求值，收益最大、依赖最少）→ `vecTableReader`（依赖 `ScanBatch`）→ `vecHashAgg`（依赖内存上限与 NULL 语义）。
  - **内存与 batch 生命周期（VEC-1）**：batch 池化 + `Reset()` 复用（算子间按约定传递所有权）；`vecHashAgg` 的 hash 表内存上限 `--vec-mem-limit`（默认 256MB），超限返回明确错误（`VecMemLimitExceeded`），**不做磁盘 spill**。
  - **NULL 三值逻辑（VEC-2）**：比较/逻辑运算遵循 SQL 三值表；批量求值与行式必须逐位一致；差分测试专门覆盖 NULL 组合（双引擎最易分叉点）。
  - **批量扫描（VEC-3）**：经 §4.2 的 `ScanBatch` 契约一次取 ≤1024 行。
  - **算子覆盖表（VEC-4）**：

    | 算子 | 向量化（v1） | 说明 |
    |---|---|---|
    | scan（tableReader） | ✅ `vecTableReader` | 依赖 `ScanBatch` |
    | filter | ✅ `vecFilter` | selection vector |
    | render（投影/表达式） | ✅ `vecRender` | 列列/列常量 |
    | aggregate | ✅ `vecHashAgg` | 内存上限见 VEC-1 |
    | insert/update/delete | ❌ | 计划含写算子 → **整体回退行式** |
    | order by / limit | ❌（v1） | 含排序 → 整体回退 |
    | join | ❌ | — |
  - **引擎选择**（对齐 CRDB `vectorize=auto`）：计划内**所有**算子有向量化实现且涉及类型受支持（v1：INT/FLOAT/BOOL）→ 整体走向量化；否则整体回退行式。session 变量 `vectorize = on|off|auto`（默认 auto）。
  - 类型覆盖：v1 只承诺定长三类型；STRING 列向量化列 v2。行/列混排桥接暂不实现。
  - **差分测试**：同一查询双引擎各执行一遍，结果集必须一致（§7）。
  - **按时间序的可砍规则（R4-5）**：**W18 末若 Step B/GC 未收口 → 直接跳过 W19–W20 向量化；W21 的 pgwire/JOIN 只在有余量时做**（砍单按时间顺序执行，不再按"重要性"倒序）。

- **session**：持有当前 Txn（autocommit；`BEGIN/COMMIT/ROLLBACK`）；**自动重试只识别 §4.3 的错误契约**。

### 4.7 数据流示例

`INSERT INTO t VALUES (1, 'a')`（t.id 主键，tableID=100 → `EncodeUvarintAscending(100)` = 单字节 `0xEC`；indexID=1 → `0x89`）：

```
REPL → parser → 适配层 AST → planner: insertNode{table: t}
     → executor: 编码 row → kv.Txn.Put(\xEC\x89 <enc(1)>, value)
     → mvcc.MVCCPut(ts) + last_ts → 同一 Batch(Sync=true) → WAL 段 N → memtable N
```

`SELECT * FROM t WHERE id = 1`：

```
parser → planner 规则命中主键点查 → scanNode{span: [\xEC\x89<enc(1)>, PrefixEnd)}
     → kv.Txn.Get → mvcc.MVCCGet: SeekGE(key+0x00) → 跳过 ts>readTS → 可见版本
```

`SELECT count(*) FROM t`（`vectorize=auto`，M4 起，类型全支持）：

```
planner 判定整条计划可向量化 → vecTableReader(ScanBatch，1024 行/批) → vecHashAgg(count)
```

### 4.8 目录结构

```
mini-crdb/
├── cmd/mini-crdb/        # 入口（cobra: start / sql / version）
├── pkg/
│   ├── lsm/              # 自研 mini-LSM：wal(段) / memtable(无锁跳表) / sstable
│   │                     #   / iterator / snapshot(读者注册表) / compaction / versionset
│   ├── kv/
│   │   ├── mvcc/         # MVCC 读写、GC 接口、ScanBatch
│   │   └── txn/          # 单机事务协调、错误契约、HLC 持久化
│   ├── keys/             # key 前缀与编码（含自研 MVCC 后缀编码与比较器）
│   ├── roachpb/          # 精简结构定义
│   ├── hlc/              # 单节点 HLC（持久化）
│   ├── catalog/          # 描述符与系统表（descriptor version）
│   ├── sql/
│   │   ├── ast/          # parser 适配层（隔离第三方 parser）
│   │   ├── sem/          # 类型、表达式求值（含三值逻辑）
│   │   ├── planner/      # 逻辑计划（含引擎选择规则）
│   │   ├── executor/     # 行式火山执行器
│   │   ├── col/          # 列式 batch（coldata 简版）（M4）
│   │   ├── vecexec/      # 向量化执行算子（M4）
│   │   └── pgwire/       # (可选) pgwire 服务端
│   └── server/           # 装配 + 生命周期 + /debug 观测端点
├── third_party/          # 裁剪拷贝（≤v24.1.0 BSL）+ NOTICE
├── testdata/             # sqllogic 风格用例
├── docs/
└── Makefile
```

## 5. 运行设计：数据目录 / 配置 / 启停

### 5.1 数据目录布局

```
<data-dir>/                  # 默认 ./mini-crdb-data
├── lsm/
│   ├── wal/                 # WAL 段（段号 = memtable 号；flush 后回收旧段）
│   └── sst/                 # L<level>-<filenum>.sst
└── logs/                    # 运行日志（按天滚动）
```

**教学数据集上限 ≤ 1–2GB**（compaction 写放大限制，见 §4.1）。

### 5.2 配置项（flag + 环境变量，M0 定稿）

| 配置 | 默认 | 说明 |
|---|---|---|
| `--data-dir` | `./mini-crdb-data` | 数据目录 |
| `--listen-addr` | `127.0.0.1:26257` | SQL 监听（REPL 直连/pgwire） |
| `--http-addr` | `127.0.0.1:8080` | debug 端点：`/debug/pprof`、`/debug/vars` |
| `--memtable-size` | `4MB` | memtable 写满阈值（触发 flush） |
| `--l0-compaction-threshold` | `4` | L0 SST 数触发 compaction |
| `--compact-check-interval` | `10m` | 后台定期检查触发 compaction（GC 低写入兜底） |
| `--gc-ttl` | `4h` | MVCC 版本保留窗口（对齐 CRDB 当前默认） |
| `--lock-wait-timeout` | `30s` | Step B 锁等待超时（§4.3） |
| `--strict-clock` | `false` | 时钟回拨超阈值时拒绝启动（默认 clamp+告警） |
| `--vec-mem-limit` | `256MB` | 向量化 hash 聚合内存上限（M4） |
| `--log-level` | `info` | 日志级别 |

（`ErrWriteStall` 的 immutable 队列上限 = 2，为内部常量，不暴露为配置。）

### 5.3 启停流程

- **启动**：创建数据目录 → 扫描 `lsm/sst/` 重建 version set（清理孤儿临时文件，求 `maxFlushedMemNum`）→ **`nextMemNum = max(所有 SST memnum, 所有 WAL 段号) + 1`** → 校验并重放段号更大的 WAL 段（段头校验；尾部 torn write 截断，中间损坏拒绝启动）→ 校验/写入 `format-version` → 读 `last_ts` 做时钟 clamp（`--strict-clock` 时超阈值拒绝启动）→ 初始化 catalog 自举 → 启动 listener 与 http debug → ready。
- **停止**（SIGINT/SIGTERM）：停 listener → 拒绝新事务、等待活跃事务结束（超时强制 abort）→ flush 当前 memtable → 关闭 WAL → 退出。

## 6. 可观测性（M1 起具备）

| 指标/能力 | 说明 | 引入 |
|---|---|---|
| `txn_conflicts` / `txn_retries` / `write_stalls` 计数器 | 按 §4.3 错误类型分类 | M1 |
| WAL sync 延迟 histogram | commit 延迟核心来源 | M1 |
| LSM 状态：memtable 大小、immutable 队列长度、WAL 段数、L0/L1 文件数、compaction 次数 | `/debug/vars` | M1 |
| `/debug/pprof` 开关 | goroutine/heap/profile | M1 |
| 活跃读者数 / 当前 GC watermark | 活跃读保护可观测 | M1 |
| intent 存活数 | Step B 落地后 | M4 |

实现：进程内计数 + `/debug/vars` 暴露；block cache 命中率（若实现 P2 block cache）与 prometheus endpoint 后续补充。

## 7. 测试与质量策略

- **单元测试**：各层单测（MVCC 可见性矩阵、编码 round-trip、执行器算子）。
- **LSM model-based 测试（P0）**：随机操作序列（put/get/del/scan/flush/compact/restart）对比 Go 有序 map 参考模型，结果必须一致；跑 `kill -9` 注入变体。
- **Pebble 测试 oracle（P0，dev-only）**：`pebble`（BSD-3）**仅在 `_test.go` 使用**（装配 cockroachkvs 比较器）；engine conformance 套件：同一随机操作序列分别打到 mini-LSM 与 Pebble，逐步比对迭代结果——同时覆盖字节级排序一致性。与 Go map 模型互补。
  - **CI 断言（R4-11）**：`go list -deps ./cmd/mini-crdb` 的输出中不得出现 `cockroachdb/pebble`；发布产物 `go tool nm` 无 pebble 符号；发布 checklist 记录该项。
- **WAL 恢复水位测试（P0-LSM-1 + P1-R4-1 验收）**：
  1. 写 3 个 memtable → flush 前 2 个 → 崩溃 → 重启：断言 `last_ts`/描述符不回退、SST 已有数据不被重放遮蔽；
  2. 已 flush 的 WAL 段被删除，`wal/` 目录大小有上界；
  3. 崩溃点注入：`rename` + `fsync(dir)` 之后、删 WAL 之前崩溃 → 重启不丢不脏；
  4. **取值规则不变量**：任意操作序列后 `max(SST footer.memnum)` 单调不减；重启后 `nextMemNum` > 所有现存 SST/段号；compaction 之后重启 `maxFlushedMemNum` 不下降、新写的段能被正常重放。
- **snapshot 语义测试（P0-LSM-2 验收）**：
  1. snapshot 创建后向同一 memtable 写入，用该 snapshot 读不到（经 `readTS` 过滤）；
  2. 连续 10k 条 autocommit 查询不产生任何 memtable freeze/flush（计数器断言）；
  3. DDL 提交与并发读描述符的交互：读到旧 version 时行为确定（重试或报错，不能静默）。
- **长扫描不阻塞写入（P1-R4-2 回归）**：1M 行扫描期间，commit p99 延迟 ≤ 基线 2 倍。
- **写停顿测试（R4-7）**：堵住 flush 后持续写入，断言 commit 在队列满后返回 `ErrWriteStall`，恢复后写入自行恢复。
- **WAL 损坏注入**：尾部 torn write → 截断启动成功；中间损坏 → 拒绝启动。
- **compaction 正确性**：同 key 去重取新、被 pin 的文件不被删除、GC watermark 语义（含活跃读者保护）、后台定期触发生效。
- **MVCC 编码字节级对拍**：`TestMVCCKeyEncoding_Golden`——固定 `(key, ts)` 向量与官方实现输出逐字节一致（覆盖 `logical=0`、`logical≠0`、空 ts）；排序测试覆盖"同一 wall、logical 0/1/2 混合 + 跨 wall"，断言迭代顺序 == 时间戳逆序；**表前缀断言：`(tableID=100, indexID=1)` 编码前两字节 == `EC 89`**。
- **HLC/时钟**：注入时钟回拨的 fake clock 单测，验证回拨后新写入对最新读可见；崩溃恢复脚本：`kill -9` 前记录 `last_ts`，重启后断言 `next_ts > last_ts` 且数据可见。
- **key 编码 fuzz**：随机 BYTES 主键 round-trip + 编码结果不含 `0x00` 断言。
- **并发正确性**：N 个并发事务随机读写 + 事后校验 SI（无脏读、无丢失更新、读快照一致）；全量测试 `go test -race`（M1 门禁）。
- **双引擎差分测试（M4）**：同一查询分别走行式与向量化引擎，结果集（含 NULL 语义）必须一致；**NULL 三值逻辑组合专项覆盖**；随机查询生成器覆盖类型组合。
- **sqllogic 风格测试**：自研 runner 执行 `testdata/*.test`，M2 起作为回归门禁。
- **Benchmark**：`kv_bench`（点写/点查/扫描，kv0/kv95 口径，见 roadmap §5），M1 出基线、M3 出对比。
- **工程**：`make build/test/lint`，golangci-lint，PR 需 `go test ./...` 全绿。

## 8. 技术风险与对策

| 风险 | 影响 | 对策 |
|---|---|---|
| **自研 LSM 正确性**（丢数据/读错误/compaction bug） | 数据损坏，违背 M1 DoD | model-based 对比测试 + Pebble oracle + crash 注入常态化（§7）；**W4 末 checkpoint：LSM 未通过 model/oracle 测试 → 砍向量化（M4 P1）保 M1 质量**；水位取值规则与不变量测试写死（P1-R4-1） |
| 自研 LSM 工作量低估 | M1 延期 | 按模块估算（§4.1，~6k 行含测试）；排期 22 人周；观测项/bench 可顺延，不砍正确性测试 |
| 自研 LSM 性能远低于 Pebble | benchmark 数字难看 | 预期内（教学实现）；只做纵向对比（roadmap §5）；WAL group commit、block cache 列 W21 性能项 |
| compaction 写放大 / 低写入场景 GC 不触发 | 大数据集退化；磁盘只涨不降 | 教学数据集上限 ≤1–2GB（§5.1）；**后台定期 compaction**（§4.1）；L1 分片列 P2 |
| 长扫描阻塞写入 | 写入饿死、基线失真 | 无锁跳表（单写多读）+ p99 回归测试（§4.1/§7） |
| Apache-2.0 parser 老旧、语法覆盖不足 | SQL 语法子集受限 | W8 spike 量化后定夺；AST 适配层隔离可替换；最差退化为裁剪 ≤v24.1.0 parser（BSL 非生产使用允许） |
| 向量化引擎类型覆盖不足 | 多数查询回退行式 | v1 只承诺 INT/FLOAT/BOOL；按时间序的可砍规则（§4.6） |
| MVCC/事务语义复杂 | M1 延期 | 拆 Step A/B：M1 先交付简化事务；Step B 在 M4 |
| 单机死锁（Step B 遇 intent 等待） | 事务悬挂 | 锁等待超时（M4）+ 后续 wait-for graph 增强（§4.3） |
| 时钟回拨导致写入不可见 | 数据"假丢失" | HLC `last_ts` 持久化 + 启动 clamp（`--strict-clock` 可拒绝启动）（§4.3） |
| 许可证（CSL/BSL）合规 | 法律风险 | 拷贝上限 ≤v24.1.0；v25/v26 只读；golden 向量仅开发期生成；pebble-free CI 断言；发布前法务 checklist（§3.3） |
| pgwire 工作量大 | M4 延期 | 只在有余量时做（按时间序砍单规则）；优先内置 REPL 体验 |
| 一人月估算偏差 | 整体延期 | 每里程碑回顾；M4 按时间序砍单规则收缩保 v0.1.0 |
