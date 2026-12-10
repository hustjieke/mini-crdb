# W2 memtable 代码评审（issue #4）

> 评审对象：issue #4「memtable：LevelDB 式无锁跳表」——分支 `4-memtable-skiplist`，未提交工作区文件
> （`pkg/lsm/skiplist.go`、`pkg/lsm/memtable.go`、`pkg/lsm/skiplist_test.go`、`pkg/lsm/memtable_test.go`）
> 前置评审：`docs/code-review-W2-plan-2026-12-10.md`（计划评审）、batch 序列化（#2，已合 `aa441a0`）
> 评审依据：`docs/lsm-design.md` §5（v1.3）、`docs/architecture.md` §4.1
> 结论：**实现正确，可以合。** 无锁并发语义（发布顺序、可见性、覆盖原子性、大小口径）逐条推演成立；发现 4 条 P3/顺手级意见，均不阻塞。

---

## 0. 独立核验

| 项 | 命令 | 结果 |
|---|---|---|
| 工作区 / 分支 | `git status --short`、`git branch --show-current` | 4 个未跟踪文件，分支 `4-memtable-skiplist` |
| 格式 | `gofmt -l pkg/lsm/` | 干净 |
| 静态 | `go vet ./pkg/lsm/` | 干净 |
| 并发门禁 | `go test -race -count=1 ./...` | 全绿 |
| 新增测试 | `go test -race -run 'TestSkiplist\|TestMemtable' -v` | 6 组全 PASS（含 `-race` 并发读写） |
| 覆盖率 | `go test -cover ./pkg/lsm` | 92.9%（batch 评审后 ~90.8% → 92.9%） |

---

## 1. 正确性核对（无锁跳表的灵魂）

- **发布顺序正确**（`skiplist.go:67-70`）：`insert` 先 `n.value.Store(&v)`，再**自底向上**逐层 `prev[i].next[i].Store(n)`。配合"key 写入后不可变"（`skiplist.go:12`），读者沿 `next` 遍历要么看不到新节点、要么看到完整节点，不会撞半成品——LevelDB 同款不变量。计划评审提醒的"node 的 next 指针必须在发布前写好、发布点用 atomic.Pointer"已落实。
- **`height` 提前抬升安全**（`skiplist.go:58-62`）：`s.height.Store(h)` 发生在链接之前，新层 `head.next` 仍是 nil，读者只是多走几层空指针，不会读到半链接节点。
- **覆盖是原子的**（`skiplist.go:52-55`）：`cur.value.Store(&v)` 整体换指针，读者 `value.Load()` 拿到旧或新值、绝不 torn；`get`（`memtable.go:38`）里 `v` 是 Load 一次的指针快照，即使并发覆盖也安全。
- **`findGE` / `findSplice` 逻辑正确**：level 0 是全量有序链表（每节点必链 level 0），高位只是加速跳步；等值匹配与 `>=` 语义都对（`skiplist.go:75-114`）。
- **大小口径 `Σ(k+v)` 正确**（`memtable.go:22-27`）：覆盖 Put→Delete 时 `-len(old.value)` 保留 key 计数；Delete 不存在 key 计入 `len(k)+0`。`TestMemtableSize` 的 14→7 手算一致。
- **`apply` 拷贝 key/value**（`memtable.go:20-21`）：落实 batch 评审 finding 4——`DecodeBatch` 与 record buffer 共享内存的坑在此堵住。
- **`m.size` / `s.rand` 仅写者访问**：注释已声明（`memtable.go:7`、`skiplist.go:16`），读者不碰；`rand.Rand` 非并发安全但只在单写者路径用，无 race。

---

## 2. 发现（P3/顺手级，均不阻塞）

| 编号 | 级别 | 位置 | 问题 | 建议 |
|---|---|---|---|---|
| M-1 | P3 | `skiplist.go:41` | 生产代码固定种子 `rand.NewSource(42)`，层高序列可预测。跳表任意层高都正确，但存在"构造 key 序列打出最坏层高分布"的理论风险，且削弱 `-race` 测试对不同形状的覆盖 | `newSkiplist` 接受 seed 注入（测试传固定 seed 复现），生产用 `time.Now().UnixNano()` |
| M-2 | P3 | `memtable.go:20-22` | `apply` 在判覆盖前就 `append` 分配 key；覆盖时 `k` 被丢弃（GC）。正确性无影响 | 微优化：先 `findGE` 判存在再决定是否拷贝 key；收益很小，不改亦可 |
| M-3 | P3 | `memtable.go:64-67` | `memtableIterator.entry()` 返回不拷贝的 `v.value`，与 `get` 的"返回拷贝"契约不一致。对 flush 是正确且必要的（只读、零拷贝），但注释只写"含 tombstone，flush 需要" | 补一句"value 与 node 共享、只读勿改"，避免 flush 实现者误改 |
| M-4 | P3 | `skiplist_test.go:60-89` | 并发测试 value 恒为 `"v"`，读者断言 `string(v) != "v"` 基本测不出 stale/torn。作为 `-race` 门禁够用，但语义断言偏弱 | value 改为 per-key 区分值（如 `v-%06d`）并精确断言，一行改动 |

---

## 3. 范围说明

本 PR 只覆盖 memtable + skiplist 组件本身（`newMemtable` / `get` / `apply` / `iterator` 均未导出，符合"先组件后组装"）。LSM 层 `Put/Get/Delete` 组装、immutable 合并读、WAL 接入、轮转、写停顿、poisoned 轮换等 W2 其余项不在本 issue，属后续。当前 `get` 只查单个 memtable，是预期。

tombstone 语义（`OpDelete`、`get` 返回 not found、iterator 保留墓碑供 flush 传播）已按 `lsm-design.md` §5 与 batch §3.2 正确落地。

---

## 4. 结论

无锁跳表 + memtable 组件实现正确，并发语义经得起推演，`-race` 全绿、覆盖率 92.9%。M-1~M-4 为 P3/顺手级，建议合入后择机处理（M-1 与 M-3 顺手做掉成本最低）。合入时记得 `git add` 这 4 个文件并提 PR。
