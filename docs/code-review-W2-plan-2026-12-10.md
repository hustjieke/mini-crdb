# W2 开发计划评审（plan review）

> 评审对象：W2 开发计划（M1/KV 层第一周，memtable + WAL 恢复水位 + 写停顿，使 put/get/delete 可用）
> 评审类型：**计划评审**（非代码评审——W2 尚未开工，本次只对计划的完备性与设计一致性做把关）
> 评审依据：`docs/lsm-design.md`（v1.2）、`docs/architecture.md` §4.1/§5.2/§5.3、`docs/roadmap.md` §3、`docs/code-review-W1b-2026-11-20.md` §4
> 结论：**计划整体靠谱，可以直接开工。** 范围、红线、DoD 与已定稿设计全部一致；但有 5 处"不写清会在写码时埋坑"的点建议补进计划（尤其 §3.2 batch 定稿）再动工，另有若干低成本小项。

---

## 0. 独立核验（基线）

| 项 | 命令 | 结果 |
|---|---|---|
| 提交 / 工作区 | `git status --porcelain`、`git log -1` | `c6fdb8d`，干净 |
| 构建 | `go build ./...` | 通过 |
| 静态 | `go vet ./...` | 通过 |
| 全量测试 | `go test ./...` | `pkg/lsm` ok、`pkg/server` ok、`cmd/mini-crdb` 无测试 |
| WAL 测试数 | `go test -list '.*' ./pkg/lsm` | 16（W1b 汇报属实） |
| WAL 哨兵 | 读 `pkg/lsm/wal.go` | `ErrWALPoisoned`（L42）、`Poisoned()`（L171）已落地（W1b N-1 已关） |
| 段号不复用 | 读 `pkg/lsm/wal.go:118-129` | `O_CREATE|O_EXCL`，失败路径清理半成品（W1b N-2 已关） |
| preallocation 形态 | 读 `pkg/lsm/wal.go:296-309` | crc 错 + 其后全零 → 尾部截断（W1b N-3 已关） |
| `--memtable-size` | 读 `pkg/server/config.go:26`、`cmd/mini-crdb/start.go:29` | 默认 4MB，flag 已接线，无需新 flag |

---

## 1. 计划 ↔ 文档/代码对账（全部一致）

| 计划断言 | 核对 |
|---|---|
| batch 一条 = 一条 WAL record（原子性来源） | ✅ `lsm-design.md` §3.3、`wal.go` Append 单 record |
| 段号 = memtable 号，永不复用，`O_EXCL` 强制 | ✅ §2/§3.1；`wal.go:120` |
| `nextMemNum = max(现存段号)+1`（W2 无 SST） | ✅ §4 通用式 `max(maxFlushed, max(段号))+1` 在 `maxFlushed=0` 时的特化 |
| immutable 上限 = 2、`ErrWriteStall` | ✅ §5、architecture §5.2（内部常量，不暴露 flag） |
| 无锁跳表 p=1/4、max 12 层、单写者 | ✅ §5 与 LevelDB `kMaxHeight=12` 一致 |
| poisoned → 轮换新段，不在原段写 | ✅ §3.3 + W1b 提醒 1 |
| 升 v1.3（当前 v1.2） | ✅ 当前 `lsm-design.md` 版本行确为 v1.2 |
| 补"新文件创建点 fsync(dir) 清单" | ✅ 正是 W1b 提醒 2，必须做 |

红线四条（段号不复用 / 不变量 4 / 读无锁写单写 / 新文件 fsync(dir)）均摘自 §2/§5 原文，无跑偏。

---

## 2. 建议补进计划再写码（P1：不写清会埋坑，共 5 条）

### 2.1 Delete 语义与 op 枚举

提案只写 `op(1B)` 未定义取值。W2 无 MVCC，`Delete` 只能走 **tombstone**。§3.2 必须补三件事：

- op 取值：`1 = Put`、`2 = Delete`，其余保留（1B 空间够用）。
- `Delete` 写 tombstone 值。
- `Get` 对 tombstone 与缺失返回同一"not found"语义。

否则 put/get/delete 三件套里 get/delete 是悬空的。

### 2.2 恢复重放的边界语义（最易写错处）

计划只写"重放进新 memtable + `nextMemNum`"，缺四个约束：

1. **重放时不得触发轮转 / 写停顿**：恢复是装回历史数据，不能因超 `--memtable-size` 就去 `CreateSegment` 造空段（幻影段号会污染 `nextMemNum`）。重放期 memtable 忽略 size 上限（或重放后作为 active，交给下一次正常写入去轮转）。
2. **`ReplaySegment` 用 `repair=true`**：崩溃留下的 torn tail 要在恢复时截断并 fsync（§3.4 语义），否则脏尾巴每次启动重走一遍。
3. **恢复收尾要新建 active 段**：算出 `nextMemNum` 后要 `CreateSegment(dir, nextMemNum)`（段头 fsync + fsync(dir)），否则启动后第一条写无处落盘。计划里"开新段"只出现在"轮转"条目，未覆盖恢复收尾。
4. **建议直接实现 §4 通用式** `nextMemNum = max(maxFlushedMemNum, max(现存段号)) + 1`，`maxFlushedMemNum` 先硬编码 0、W3 接入 SST 扫描——避免 W3 改到已测过的恢复路径。

### 2.3 poisoned 轮换机制精确化

看 `wal.go`：**首次写失败返回底层错误**（`"lsm: wal append: %w"`，L164），只有**后续** Append 才返回 `ErrWALPoisoned`（L151）。因此：

- 轮换触发条件是 **"Append 返回任意错误 且 `Poisoned()==true`"**，不能只匹配 `ErrWALPoisoned`。
- 测试**注入写失败（短写/ENOSPC stub）**，不是直接注入 sentinel；断言轮换发生 + 旧段可重放到 good offset。
- **失败的这条 batch 必须拒绝（不 ack）**，不能在轮换后悄悄重试——它没 Sync 过，不满足不变量 4。
- 明确 **poison 时 memtable 也要轮转**的原因：段 ↔ memtable 一一对应（memtable 数据只能落在一个 WAL 段），不是因为 memtable 坏了。这个部分满的 memtable 转 immutable 会占一个队列位，属预期。

### 2.4 写停顿边界 + W2 无 flush 的可用性上界

- 明确：触发停顿的**那整条 batch 被拒绝**（不 Append WAL、不插入 memtable），只在"active 写满要轮转、而队列已满"的边界发生；还能塞进 active 的小写不受影响。
- **W2 无 flush（out of scope），immutable 队列永不排空** → "可用"有界：约 1 active + 2 immutable ≈ 3 个 memtable（默认 4MB → ~12MB）之后**永久停顿**。非 bug，但要在计划/文档写明"W3 flush 落地后自动解除"。§9 把 `TestWriteStall` 标为 W2/W5 即此意：W2 只验**触发**，**解除**留 W3/W5。

### 2.5 比较器注入，别写死 `bytes.Compare`

W2 用原始字节 key，W3 才引入 MVCC 编码 + 比较器（§2：比较器是"全 LSM 唯一排序依据"）。跳表/memtable 排序应通过**构造参数注入比较器**（W2 传 `bytes.Compare` 占位，W3 换 MVCC 比较器），而非写死在跳表内。W2 无 SST、数据不落盘，无迁移问题，但 API 层不预留则 W3 返工。

---

## 3. 低成本小项（P2，顺手做）

- **batch 解码严格校验**：payload 有 CRC 兜底磁盘损坏，但**序列化 bug** 会产生"CRC 合法、内部不一致"的 batch。解码/重放加断言"解析后消费字节数 == payload 长度，否则 `ErrBatchCorrupt`"；`count ≥ 1` 也定义一下（与 WAL `Append` 拒空 payload 对齐）。
- **`--memtable-size` 口径**：定义"大小"是 `len(key)+len(value)` 还是含跳表 node/arena 开销（LevelDB 用 arena 内存占用）。直接影响 `TestWriteStall` 压满多少条才停。
- **Get 读路径写清**：合并 active + ≤2 个 immutable（新→旧），并明确 Get 返回契约（`(value []byte, found bool, err error)` vs 哨兵错误）。
- **集成点口径**：DoD 写"kill 进程 → 重启可见"，测试条目写"模拟重启"。W2 用**进程内 close+reopen** 即可（真 kill -9 脚本 roadmap 排 W5）；同时明确 `server.Start()` 这周是否接上 LSM open/recover——若 DoD 要"kill 进程"就必须接 server，工作量多一截。

---

## 4. 测试建议（实操）

- `TestWriteStall` 用**很小的 memtable-size**（如 64KB/1KB 配置），别用默认 4MB——否则要写 ~12MB 才触发，慢且脆。
- 跳表 `-race` 并发读写经典坑：**node 的 `next` 指针必须在节点发布前全部写好**，发布点用 `atomic.Pointer`（Load/Store 自带 happens-before）；读路径沿 `next` 走时不得用非原子写去改已发布节点。architecture §4.1 已用 `-race` 当门禁兜底，实现时盯紧。

---

## 5. 排期观察（不影响技术判断）

评审日系统时间为 **2026-12-10**，而 roadmap §3 里 W2 窗口是 **11/30–12/04**，已过约一周（已进入 W3 窗口 12/07–12/11）。若本计划现在才开工，W2 已滑期 ~1 周。建议在 roadmap §7（变更管理）记一笔实际 vs 排期，别让 M1（2027-01-01）在无记录下悄悄吃掉 W6 元旦缓冲。

---

## 6. 结论

计划可开。建议顺序：先补 §3.2 batch 格式（op 枚举 / Delete tombstone / 解码校验）+ 第 2.2、2.3 两条边界语义进文档（顺手升 v1.3），再写 memtable → 并发模型 → 恢复 → 写停顿/poisoned，测试随走。第 2.2、2.3、2.4 若只写码不落文档，实现评审时大概率被打回。
