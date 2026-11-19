# mini-LSM 设计文档（W1 定稿）

> 版本：v1.0　日期：2026-11-19
> 本文是 `docs/architecture.md` §4.1 的实现级细化：字节格式、取值规则、恢复流程与不变量。语义以本文为准；概念与权衡见架构文档。
> 对应里程碑：M0（W1）交付 WAL 段原型；W2 memtable+水位；W3 SSTable；W4 归并迭代器/snapshot/compaction。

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
  payload(len B)  一个 Batch 的完整序列化（编码在 W2 定义；W1 原型视为不透明字节）
```

### 3.3 写入规则

- **一个 Batch 序列化为一条 record**（原子性来源）。
- `Append` 追加后缓冲在内存；`Sync` 落盘并 fsync。事务 commit 必须 Sync（见架构 §4.3）。
- 段满策略：无（段随 memtable 轮转，不按大小切分）。

### 3.4 重放与损坏处理（确定性规则）

从头顺序解析；在 offset X 处失败时按下表处理（X = 最后一条完好 record 的末尾）：

| 情形 | 判定 | 处理 |
|---|---|---|
| 段头短读 / magic / version 不符 | 段不可用 | **拒绝启动**（`ErrWALCorrupt`） |
| record 头短读（距 EOF < 8B） | 尾部 torn write | **截断到 X** + 告警，继续 |
| len > 64MiB | 中间损坏（torn write 不会改写已写字节） | **拒绝启动** |
| payload 短读（len 合法但字节不足） | 尾部 torn write | **截断到 X** + 告警，继续 |
| crc 不符，且该 record 恰好结束于 EOF | 尾部损坏 | **截断到 X** + 告警，继续 |
| crc 不符，且其后还有字节 | 中间损坏 | **拒绝启动** |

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
  | rename + fsync(dir) 之前 | 新 SST 不可见 → 段号 > 旧 maxFlushed → WAL 被重放 | 不丢 |
  | rename + fsync(dir) 之后、删段之前 | 新 SST 可见 → maxFlushed 含它 → 段被跳过 | 不丢不脏（重放幂等性不依赖） |
  | 删段之后 | 数据在 SST 中 | 正常 |

## 5. memtable 与并发模型（W2 实现依据）

- **无锁跳表**（LevelDB 式）：全局写锁已保证**单写者**；插入用 `atomic.Pointer`（按随机层高链接）；**读路径不持锁**（单写 + 多读无锁）。随机层高：`p = 1/4`，最大 12 层（期望值足够 4MB 数据）。
- **单写者**：commit 路径持全局写锁：序列化 batch → WAL append → fsync（Sync 时）→ memtable 插入。
- **轮转**：active 写满（`--memtable-size`，默认 4MB）→ 原子切换为 immutable 并入队 → 开启新 memtable + 新 WAL 段。
- **写停顿**：immutable 队列上限 = 2（内部常量）；超过则 commit 返回 `ErrWriteStall`（归 `TxnRetryable` 类），flush 完成后自动解除。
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
| 2 | 尾部 torn write 截断 | `TestTornTail*`（W1） |
| 3 | 中间损坏拒绝启动 | `TestBadCRCMiddle*` / `TestInsaneLen`（W1） |
| 4 | 段号永不复用；nextMemNum 恢复 | `TestNextMemNumAfterRestart`（W3–W4） |
| 5 | maxFlushedMemNum 单调不减 | `TestMemNumMonotonic`（W4–W5） |
| 6 | flush 后段回收；rename 后删段前崩溃不丢不脏 | `TestSegmentRecycled` / `TestCrashBetweenRenameAndDelete`（W3–W5） |
| 7 | snapshot 不冻结；10k autocommit 无 flush | `TestSnapshotNoFreeze`（W5） |
| 8 | 长扫描不阻塞 commit（p99 ≤ 2×） | `TestScanDoesNotBlockCommit`（W5） |
| 9 | 写停顿触发与恢复 | `TestWriteStall`（W2/W5） |
| 10 | 已 ack 不丢（kill -9） | 崩溃恢复脚本（W5） |
