# mini-LSM 设计文档（W1 定稿）

> 版本：v1.4　日期：2026-12-15
> 本文是 `docs/architecture.md` §4.1 的实现级细化：字节格式、取值规则、恢复流程与不变量。语义以本文为准；概念与权衡见架构文档。
> 对应里程碑：M0（W1）交付 WAL 段原型；W2 memtable+水位；W3 SSTable；W4 归并迭代器/snapshot/compaction。
>
> 变更记录：
> - v1.4（2026-12-15）：按 DB commit 路径评审（PR #7）修订——§3.3 补 Sync 失败语义（回退到 syncedOff + poison）；§5 明确 batch 原子性 = 崩溃原子性，并发可见性原子性由 W3 readTS 保证；§4 恢复流程补空段处理。
> - v1.3（2026-12-10）：按 W2 计划评审（docs/code-review-W2-plan-2026-12-10.md）定稿 W2 前置设计——§3.2 batch 序列化格式（op 枚举 / Delete tombstone / 解码严格校验）；§4 恢复流程边界语义；§5 比较器注入、大小口径、Put/Delete/Get 契约、poisoned 轮换机制、写停顿边界与 W2 无 flush 上界。
> - v1.2（2026-11-27）：按 W1b 评审（docs/code-review-W1b-2026-11-20.md）修订——§3.3 补建段失败清理与段号约定、poison 哨兵 `ErrWALPoisoned`；§3.4 补"crc 错 + 其后全零（preallocation 形态）截断"行。评审 N-7（zero 扫描上限）驳回，理由见 §3.4 规则依据。
> - v1.1（2026-11-19）：按 W1 代码评审（docs/code-review-W1-2026-11-19.md）修订——§3.3 写入失败语义（poison + 回退截断）与建段持久性（段头 fsync + fsync(dir)）；§3.4 补 len==0 行、细化零填充尾部与 insane len 判据；§4 崩溃窗口补"建段"行；§6.2 补 footer_len 上限。
> - v1.0（2026-11-19）：W1 定稿。

## 1. 范围与裁剪清单

实现：WAL（段）、memtable（无锁跳表）、SSTable（L0/L1）、归并迭代器、snapshot（读者注册即 pin）、compaction（L0→L1 归并）、version set、恢复流程、GC 钩子（W18 实现）。

不做：压缩、merge operator、range tombstone、column family、prefix bloom、subcompaction、MANIFEST 版本化（目录扫描 + WAL 段水位替代）。
可选（P2）：bloom filter、block cache、WAL group commit、L1 分片、多层 leveled、`debug compact` 命令。

## 2. 术语与核心不变量

- **memnum**：memtable 序号，从 1 起单调递增，**永不复用**。WAL 段号 == 其服务的 memnum。
- **encoded key**：`userKey || 0x00 || [版本后缀]`（格式见 architecture §4.1）；LSM 内所有 key 都是 encoded key。
- **比较器**：`Compare(a, b)`——user key 部分升序；空后缀在前；版本归一化后反向比较（最新版本排最前）。**全 LSM 唯一排序依据**（W3 与编码一起在 `pkg/keys` 落地）。
- 不变量（每条都有测试映射，见 §9）：
  1. 同一 encoded key 不会被两个不同值写入（Step A：commit ts 唯一；Step B：intent 在独立 lock 前缀）。
  2. `maxFlushedMemNum` 单调不减。
  3. `nextMemNum > max(所有现存 SST 的 memnum, 所有现存 WAL 段号)`。
  4. 已 ack（Sync 返回成功）的写，崩溃重启后可见（WAL 段被重放或已入 SST）。
  5. 段号 ≤ 某 SST 的 memnum 的 WAL 段，只在该 SST `rename` + `fsync(dir)` 成功后删除。

## 3. WAL 段格式（W1 实现）

### 3.1 文件

- 路径：`<data-dir>/lsm/wal/`，文件名 `%06d.log`（段号，如 `000001.log`；超过 999999 时自然扩展位宽）。
- 段与 memtable 一一对应；memtable 写满转 immutable 时开启新段。

### 3.2 字节布局

```
段头（6B，固定）：
  magic(4B)      = 'M','L','S','1'
  version(2B LE) = 1

record（顺序排列，直至 EOF）：
  len(4B LE)      payload 长度；合法范围 1..64MiB（超出即损坏）
  crc(4B LE)      crc32(Castagnoli)(payload)
  payload(len B)  一个 Batch 的完整序列化（格式见下）

Batch 序列化（W2 定稿）：
  count(u32 LE)   entry 数，必须 ≥ 1（与 WAL Append 拒空 payload 对齐）
  entry × count：
    op(1B)        1 = Put、2 = Delete；其余取值保留
    klen(u32 LE)  key 长度（≥ 1）
    key(klen B)
    vlen(u32 LE)  value 长度（Put 可为 0；Delete 必须为 0——tombstone 由 op 标识）
    value(vlen B)

解码严格校验：解析后消费字节数必须恰好等于 payload 长度，否则 ErrBatchCorrupt
（crc 兜磁盘损坏，此断言兜序列化 bug）。
```

### 3.3 写入规则

- **一个 Batch 序列化为一条 record**（原子性来源）。
- `Append` 把 header+payload 合成单个 buffer 做 full-write 循环；`Sync` 落盘并 fsync。事务 commit 必须 Sync（见架构 §4.3）。
- **写失败语义**（ENOSPC 短写等）：回退截断到本次 `Append` 起点（段保持可重放），writer 进入 poisoned 状态——后续 `Append` 一律返回 `ErrWALPoisoned`，调用方据 `Poisoned()` 判定并**轮换新段**，不得在原段上继续写（W2 的 memtable 轮转路径处理）。
- **Sync 失败与 Append 失败同等对待**：record 可能已进 page cache，不回退则后续 Sync 会把"已报错"的 batch 顺带刷盘（失败 batch 变 durable，客户端重试会二次应用）。因此 Sync 失败时回退截断到**最近一次 Sync 成功的偏移**（`syncedOff`，丢弃本次所有未 ack record）+ poison writer。边界：fsync 失败语义上"结果未知"（数据可能已部分落盘），回退为尽力而为。poisoned 后 `Append`/`Sync` 均返回 `ErrWALPoisoned`，`Close` 始终可用。
- **建段持久性**：`CreateSegment` 写完段头后 `fsync(文件)` + `fsync(目录)`；否则崩溃可能让段文件随未落盘的目录项一起消失，已 ack 的写无从重放（不变量 4）。建段中途失败会清理半成品文件（供重试）；但**段号一旦创建成功过即不复用**——写失败/轮换时调用方必须推进 nextMemNum，另起新号。
- 段满策略：无（段随 memtable 轮转，不按大小切分）。

### 3.4 重放与损坏处理（确定性规则）

从头顺序解析；在 offset X 处失败时按下表处理（X = 最后一条完好 record 的末尾）：

| 情形 | 判定 | 处理 |
|---|---|---|
| 段头短读 / magic / version 不符 | 段不可用 | **拒绝启动**（`ErrWALCorrupt`） |
| record 头短读（距 EOF < 8B） | 尾部 torn write | **截断到 X** + WARN 日志，继续 |
| len == 0，且 X..EOF 全为零字节 | 零填充尾部（崩溃时未写落的 extent 读为 0；全零区域不可能解析出合法 record） | **截断到 X** + WARN 日志，继续 |
| len == 0，但其后有非零字节 | 中间损坏 | **拒绝启动** |
| len > 64MiB，且 record 声称范围超出 EOF | 尾部垃圾（torn / 位翻转） | **截断到 X** + WARN 日志，继续 |
| len > 64MiB，且其后还有足够字节 | 中间损坏 | **拒绝启动** |
| payload 短读（len 合法但字节不足） | 尾部 torn write | **截断到 X** + WARN 日志，继续 |
| crc 不符，且该 record 恰好结束于 EOF | 尾部损坏 | **截断到 X** + WARN 日志，继续 |
| crc 不符，但该 record 之后至 EOF 全零 | 尾部损坏（preallocation / 未写落 extent 形态；全零区域无合法 record） | **截断到 X** + WARN 日志，继续 |
| crc 不符，且其后还有非零字节 | 中间损坏 | **拒绝启动** |

规则依据：

- **截断不丢已 ack 数据**：Append 顺序写、commit 时 Sync，已 ack 数据必在最后一次 fsync 之前的字节前缀内；fsync 成功的前缀崩溃后必须完好可见（否则是硬件/文件系统违约，超出 WAL 规则能处理的范围）。因此首个损坏点之后的任何数据都未被 ack。
- **零扫描不设上限**（评审 N-7 驳回理由）：段大小受 memtable 轮转约束（默认 4MB 量级），全零扫描是启动期一次性 O(段大小) 开销，可接受；若设上限反而与 preallocation（未来 P2 优化）冲突——预分配段的合法零尾部可能超过任意固定上限。届时如引入超大预分配再重议。
- 截断后立即 fsync，让修好的段持久，避免下次重放再走一遍。
- 所有截断必须由调用方记 WARN 日志（段号、GoodOffset、丢弃字节数）；`wal_tail_crc_errors` 等指标随 M1 指标设施接入。
- 逃生口：程序级修复入口为 `ReplaySegment(repair=true)`；面向用户的 `debug wal-repair` CLI 推迟到 W5（与崩溃恢复 tooling 一并实现）。

## 4. 恢复水位与取值规则（P0-LSM-1 / P1-R4-1 定稿）

- SST footer 记录**来源 memnum**：
  - flush 输出：来源 = 被 flush 的 memtable 的 memnum；
  - compaction 输出：**来源 = `max(所有输入文件的 memnum)`**。
- `maxFlushedMemNum = max(所有现存 SST 的 memnum)`（无 SST 时为 0）。
- 恢复时**只重放段号 > `maxFlushedMemNum` 的 WAL 段**，按段号升序。
- 恢复后 **`nextMemNum = max(maxFlushedMemNum, max(现存 WAL 段号)) + 1`**。
- **段回收**：flush 的 SST `rename` + `fsync(dir)` 成功后，才允许删除段号 ≤ 该 SST memnum 的 WAL 段。
- 崩溃窗口：

  | 崩溃点 | 重启行为 | 结果 |
  |---|---|---|
  | 建段（段头 fsync + fsync(dir)）完成之前 | 段文件可能随目录项一起不可见 | 不丢已 ack：该段不可能含已 ack 的写（首个 ack 只能发生在建段完成后的 Sync） |
  | rename + fsync(dir) 之前 | 新 SST 不可见 → 段号 > 旧 maxFlushed → WAL 被重放 | 不丢 |
  | rename + fsync(dir) 之后、删段之前 | 新 SST 可见 → maxFlushed 含它 → 段被跳过 | 不丢不脏（重放幂等性不依赖） |
  | 删段之后 | 数据在 SST 中 | 正常 |

- 恢复流程（W2 落地，边界语义）：
  1. `ListSegments` 按段号升序逐段 `ReplaySegment(repair=true)`——崩溃留下的 torn tail 当场截断并 fsync（§3.4），避免每次启动重走一遍。
  2. 重放把 batch 应用进**单个 memtable，忽略 size 上限、不触发轮转/写停顿**——装回历史数据，不得造幻影段污染 nextMemNum。
  3. `nextMemNum = max(maxFlushedMemNum, max(现存段号)) + 1`（通用式；W2 无 SST，`maxFlushedMemNum` 恒为 0，W3 接入 SST 扫描时勿改本路径）。
  4. `CreateSegment(nextMemNum)` 建 active 段（段头 fsync + fsync(dir)），重放所得 memtable 作为 active；若已超 memtable-size，首次写入前先轮转。
  5. W2 验证口径：进程内 Close + Open 模拟重启（kill -9 脚本留 W5）；`server.Start` 接入 LSM 留 W3。
  6. 空段（仅段头、无 record）直接跳过重放——Open 预先建空段是正常形态，恢复时不得因此重复建段。

## 5. memtable 与并发模型（W2 实现依据）

- **无锁跳表**（LevelDB 式）：全局写锁已保证**单写者**；插入用 `atomic.Pointer`，节点**自底向上逐层发布**（LevelDB 同款：上层链接建立前下层已完整，读路径沿 next 遍历不会看到半成品节点）；**读路径不持锁**（单写 + 多读无锁）。随机层高：`p = 1/4`，最大 12 层（期望值足够 4MB 数据）。
- **比较器注入**：memtable/跳表构造时传入比较器（W2 传 `bytes.Compare` 占位，W3 换 MVCC 比较器）——比较器是全 LSM 唯一排序依据（§2），不得写死在跳表内。
- **单写者**：commit 路径持全局写锁：序列化 batch → WAL append → fsync（Sync 时）→ memtable 插入。
- **batch 原子性 = 崩溃原子性**：一个 batch = 一条 WAL record，恢复时要么全部重放要么全部丢弃。多 entry batch 在 memtable apply 期间可能被并发读**部分观察**到——并发可见性原子性由 W3 的 MVCC readTS / 写序列号保证；W2 无事务，此为已知边界（单 key Put/Delete 不受影响）。
- **大小口径**：memtable 大小 = `Σ(len(key)+len(value))`（live entries；同 key 覆盖按差值调整；跳表 node 开销不计）——近似值，仅用于轮转阈值与测试。
- **Put/Delete 语义**：Put 覆盖同 key；Delete 写 tombstone entry（op=2、vlen=0）。Get 合并 active + immutable（**新→旧**）取第一条，tombstone 与缺失同一 not found；契约 `Get(key) (value []byte, found bool, err error)`，value 返回拷贝。
- **轮转**：active 写满（`--memtable-size`，默认 4MB）→ 原子切换为 immutable 并入队 → 开启新 memtable + 新 WAL 段。
- **写停顿**：immutable 队列上限 = 2（内部常量）。active 写满需轮转**而队列已满**时，**整条 batch 被拒绝**（不写 WAL、不进 memtable），commit 返回 `ErrWriteStall`（归 `TxnRetryable` 类）；还能塞进 active 的写不受影响。flush 完成后自动解除。**W2 尚无 flush：约 1 active + 2 immutable（默认 ≈12MB）后永久停顿，属预期**——W3 flush 落地后自动解除；W2 只验"触发"，"解除"留 W3/W5。
- **poisoned 轮换**：触发条件 = WAL `Append` 返回错误**且** `Poisoned()==true`（首次失败返回底层错误；其后的 Append 才返回 `ErrWALPoisoned`）。失败的 batch 整条拒绝——**不 ack、不在新段重试**（未 Sync，不满足不变量 4）。段 ↔ memtable 一一对应，轮换 WAL 段必须同时轮转 memtable（部分满的 memtable 转 immutable 占一个队列位，属预期）。
- **version set**：当前 SST 集合（L0 列表按 memnum 排序 + L1 列表）由 version set 持有，引用计数；读者注册（§7）持引用；compaction 原子切换；refcount=0 才删文件。

## 6. SSTable 格式（W3 实现依据）

### 6.1 文件

- 路径：`<data-dir>/lsm/sst/`，文件名 `L<level>-<filenum>.sst`（filenum 全局单调递增）。
- 写入流程：写 `<name>.tmp` → fsync → rename → fsync(dir)；启动时清理孤儿 `.tmp`。

### 6.2 字节布局

```
[data block]* → [index block] → [footer]

data block（前缀压缩，restart interval = 16）：
  entry        := shared_len(varint) non_shared_len(varint) value_len(varint)
                  key_delta(non_shared_len B) value(value_len B)
  每 16 个 entry 一个 restart point（shared_len = 0）
  block 尾部   := restart_offsets[](u32 LE × n) + num_restarts(u32 LE)

index block（每个 data block 一条，按序）：
  sep_len(u32 LE) sep_key offset(u64 LE) len(u64 LE)
  sep_key = 对应 data block 的 largest key（教学简化，不做 shortest separator）

footer（变长，从文件尾定位）：
  index_offset(u64 LE) index_len(u64 LE)
  entry_count(u64 LE) memnum(u64 LE)
  smallest_len(u32 LE) smallest largest_len(u32 LE) largest
  footer_len(u32 LE)   // 以上所有字段的总字节数（不含自身与 magic）
  magic(8B)            = 'M','S','S','T','0','0','0','1'

读取：读文件尾 12B → footer_len + magic → footer 起点 = size − 12 − footer_len。
`footer_len` 合法上限 64KB（footer 仅含定长字段 + smallest/largest 两个 key）；读出超限即 `ErrSSTCorrupt`，拒绝打开该文件。
```

- block 大小目标 32KB（未压缩，教学值）；点查用 index block 定位后读单个 data block。
- 可选 P2：filter block（bloom）。

## 7. iterator 与 snapshot（读者注册即 pin）

- **归并迭代器**：min-heap 合并 memtable / immutable×n / L0（新→旧）/ L1；同 key 跨层取更新层；按比较器排序。
- **snapshot（不冻结）**：{ SST 集合引用 + memtable/immutable 只读引用 + readTS }；MVCC 隔离由 readTS 过滤（架构 §4.1）。
- **读者注册即 pin（唯一机制）**：创建 snapshot 时向**活跃读者注册表**注册 readTS 并挂上 SST 集合引用；Close 时注销释放。compaction 只删 refcount=0 的文件；GC watermark = `min(注册表最小 readTS, now − gc.ttl)`（无读者时退化为 `now − gc.ttl`）。

## 8. flush / compaction / GC

- **flush**：immutable 队首 → L0 SST（footer.memnum = 该 memtable 的 memnum）→ rename + fsync(dir) → version set 切换 → 删除对应 WAL 段。
- **compaction 触发**：
  1. L0 文件数 ≥ `--l0-compaction-threshold`（默认 4）；
  2. 后台定期检查（`--compact-check-interval`，默认 10m）：有 L0 文件且有数据可能超 `gc.ttl`。
- **compaction 执行**：全部 L0 + 全部 L1 归并为一个新 L1 SST；同 key 去重（取新层）；**GC 钩子**（W18）：丢弃 `ts < watermark` 的旧版本；输出 footer.memnum = `max(输入 memnum)`。
- **写放大**：每次重写整个 L1；教学数据集上限 ≤ 1–2GB。
- **DROP TABLE**：描述符标记 dropped + 后台删除作业（复用 backfill 框架，可续跑），不做 range tombstone。

## 9. 不变量与测试映射

| # | 不变量 | 测试（所在周） |
|---|---|---|
| 1 | WAL 段头校验、record round-trip | `TestSegmentHeader` / `TestAppendReplayRoundtrip`（W1） |
| 2 | 尾部 torn write / 零填充尾部截断 | `TestTornTail*` / `TestZeroFilledTail` / `TestInsaneLenTail` / `TestBadCRCZeroTail`（W1） |
| 3 | 中间损坏拒绝启动 | `TestBadCRCMiddle` / `TestInsaneLenMiddle` / `TestZeroFilledMiddle`（W1） |
| 3a | WAL 写失败不破坏段（poison + 回退截断）；建段含 dir fsync | `TestAppendShortWrite` / `TestCreateSegmentDirSync`（W1） |
| 3b | batch 解码严格校验（消费字节数 == payload 长度，count ≥ 1） | `TestBatchDecodeCorrupt`（W2） |
| 4 | 段号永不复用；nextMemNum 恢复 | `TestNextMemNumAfterRestart`（W3–W4） |
| 5 | maxFlushedMemNum 单调不减 | `TestMemNumMonotonic`（W4–W5） |
| 6 | flush 后段回收；rename 后删段前崩溃不丢不脏 | `TestSegmentRecycled` / `TestCrashBetweenRenameAndDelete`（W3–W5） |
| 7 | snapshot 不冻结；10k autocommit 无 flush | `TestSnapshotNoFreeze`（W5） |
| 8 | 长扫描不阻塞 commit（p99 ≤ 2×） | `TestScanDoesNotBlockCommit`（W5） |
| 9 | 写停顿触发与恢复 | `TestWriteStall`（W2/W5） |
| 10 | 已 ack 不丢（kill -9） | 崩溃恢复脚本（W5） |
