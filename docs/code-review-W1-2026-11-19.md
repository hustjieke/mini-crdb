# W1 / M0 代码评审（commit `a77a303`）

> 评审对象：`feat: W1/M0 工程骨架 + mini-LSM 设计文档 + WAL 段原型`
> 评审时间：2026-11-19　评审人：DSH
> 结论：**M0 DoD 3/3 达成，可以进 W2**。但 WAL 有 **3 个 P1 持久性/恢复边界问题**，建议在 W2 的"memtable + 水位落地"之前修掉——W2 之后所有代码都建在"段文件语义"上，越晚改代价越大。

## 0. 我独立核验的部分（不是复述汇报）

| 项 | 我实际跑的命令 | 结果 |
|---|---|---|
| 提交与工作区 | `git log -1`、`git status --porcelain` | `a77a303`，工作区干净 |
| 构建 | `go build ./...` | 通过 |
| 静态检查 | `go vet ./...`、`gofmt -l .` | vet 无输出；gofmt 无待格式化文件 |
| 测试 | `go test -race -count=1 ./...` | `pkg/lsm` ok（1.02s）；其余包无测试 |
| 覆盖率 | `go test -cover ./pkg/lsm` | **87.9%** |
| 依赖 | `make check-deps`、`go list -deps ./cmd/mini-crdb \| grep -c pebble` | 通过；**0** 个 pebble 依赖 |
| 烟测：空服务 | `start --data-dir /tmp/... --listen-addr 127.0.0.1:26299 --http-addr 127.0.0.1:18099` | `/debug/vars` 含 `cmdline` / `memstats` / `mini_crdb_started_at`；`/debug/pprof/` 返回 200 |
| 烟测：占位 SQL | `cat <&3` 连 26299 | 返回 `mini-crdb: SQL interface not implemented yet (M2)` |
| 烟测：端口冲突 | 第一实例在跑时再起一个 | 报 `listen sql: ... bind: address already in use`，退出码 1（错误信息清晰） |
| 烟测：优雅停机 | `kill -INT` | 退出码 **0**，日志 `shutting down`；数据目录生成 `lsm/wal`、`lsm/sst`、`logs` |

DoD 对照：**① 启动空服务 ✓　② LSM 设计文档 ✓（`docs/lsm-design.md`，9.4KB，含格式/规则/不变量-测试映射）　③ WAL 原型 + `-race` ✓（10 个测试全绿）**。

> 小出入：汇报写"9 个测试"，实际是 **10** 个（`go test -list` 列出 10 个 `Test*`）。不影响结论，但数字以后再核一遍更稳。

## 1. P1：必须在 W2 之前修（都集中在"段文件的持久性边界"）

### P1-1　`Append` 短写与"写失败后继续写"会把段变成永久不可恢复

`pkg/lsm/wal.go:108-113`

```go
if _, err := w.f.Write(hdr[:]); err != nil { return err }
n, err := w.f.Write(payload)
w.off += int64(recordHeaderLen + n)
return err
```

两个问题：

1. **忽略短写**：`n != len(payload)` 时函数只返回 `err`。`io.Writer` 契约要求 `n < len(p)` 时返回非 nil error，但**调用方仍必须检查 n**；`os.File` 在 ENOSPC 下典型行为就是 `n > 0 && err != nil`。此刻段里留下"头 + 半个 payload"。
2. **没有 poisoning**：返回 err 后 writer 仍可用，下一次 `Append` 会紧接半个 payload 继续写 → 段内 framing 永久错位。重放时这条 record 的 crc 必然不符，而它**不在 EOF**（后面还有新 record）→ 按 §3.4 判为"中间损坏"→ **拒绝启动**。

即：**一次磁盘写满（ENOSPC）之后，即使磁盘恢复，这个数据库也起不来了**——而 ENOSPC 恰好是最常见的故障之一。

**建议**：把 `header+payload` 合成一个 buffer 做 full-write 循环；任何写失败后 `w.failed = true`，后续 `Append` 直接返回 "writer poisoned"；并在失败时把自己写坏的尾巴 `Truncate` 回本次 append 的起始偏移（writer 本来就持有 `off`，正好可以用于此），使段可继续使用。

**测试**：可注入的 `io.Writer` 包装（`shortWriter`，第 N 次写只写一半并返回 ENOSPC 形态错误）→ 断言：失败后 `Append` 返回错误、段重放不报 `ErrWALCorrupt`、已成功的历史 record 全部可读。

### P1-2　段文件创建后没有 `fsync(dir)`，崩溃后可能整段消失

`pkg/lsm/wal.go:82-96`（`CreateSegment`）、`docs/lsm-design.md` §2 不变量 4、§4 崩溃窗口表

`CreateSegment` 写完 6B 段头就返回，没有 `fsync(dir)`。于是存在这条路径：

1. 新建段 `000007.log`（目录项未落盘）；
2. 事务 commit → `Append` + `Sync`（文件数据已落盘，**客户端收到 ack**）；
3. 进程崩溃；
4. 重启：**目录项未持久化 → 文件不存在** → `ListSegments` 看不到段 7 → 重放不了 → **已 ack 的写全部丢失**。

这直接和设计文档 §2 不变量 4（"已 ack 的写崩溃后可见"）冲突，也和 §4 崩溃窗口表（只列了 rename/删段两个窗口）不一致。

**建议**：`CreateSegment` 写完段头后 `f.Sync()` + `fsync(dir)`（或把 dir fsync 挂在"第一次 Sync 之前"的路径上）；并在 §3.3、§4 崩溃窗口表补上"段创建"这一行。

**测试**：`TestCreateSegmentDirDurable` —— 用可注入的 dir-sync 计数器断言"创建段时确实调用了 dir fsync"（行为级断言；真实崩溃测试留到 W5 的 `kill -9` 脚本）。

### P1-3　零填充/垃圾尾部会被判成"中间损坏"→ 拒绝启动，且没有逃生口

`pkg/lsm/wal.go:182-187`、`docs/lsm-design.md` §3.4 表格

§3.4 的理由是"torn write 不会改写已写字节"，但真实崩溃常见形态恰恰是**尾部块被零填充**：record 头位置全 0 → `length == 0` → 命中 `length == 0 || length > maxRecordSize` 分支 → `ErrWALCorrupt` → **拒绝启动**。`TestInsaneLen` 构造的 `len = 1<<30` 在 EOF 处也可能来自零填充，而不是逻辑 bug。

**这里其实是个取舍，不是纯 bug**：严格判定能抓真正的位腐，但对"一次崩溃"过于严苛，而且当前**没有任何修复命令**，用户只能手工 `truncate` 文件。

**建议二选一（推荐同时做）**：

1. 判据改为"看这条 record 是否在文件尾"：`off+recordHeaderLen == size` 或 `off+recordHeaderLen+len > size` → 按尾部 torn 截断；只有"头之后还有足够字节"才判中间损坏。
2. **加逃生口**：`mini-crdb start --wal-repair=truncate-tail`（或 `debug wal-repair` 子命令），明确打印"将从 X 截断、丢弃 N 字节"，让严格判定变成可操作的安全阀。

无论选哪个，§3.4 表格都要补上 `len == 0` 这一行（代码里有这个分支，文档没有）。

## 2. P2 / Nit

| 编号 | 位置 | 问题 | 建议 |
|---|---|---|---|
| P2-1 | `wal.go:194-200` | 尾部 crc 不符被**静默截断**：若该 record 已 `Sync` 成功，crc 错更可能是位腐/介质错误而非 torn write，静默丢一条已 ack 记录只留一行日志 | 区分"短读"（明确 torn）与"读满但 crc 错"（可疑）：后者默认报错并要求 P1-3 的 `--wal-repair` 显式确认；同时加指标 `wal_tail_crc_errors` |
| P2-2 | `wal.go:211-221` | `truncateTail` 里 `f.Truncate(off)` 后没有 `fsync` | 截断后 `Sync()`，让"修好的段"立刻持久，避免下次重放又走一遍 |
| P2-3 | `wal.go:45,95,112` | `SegmentWriter.off` 只累加、**从未被读取**（无段大小上限、无恢复后追加路径）——正好可以用于 P1-1 的回退截断 | 保留并用于"失败回退 + 段大小统计"；否则删掉，避免误导 |
| P2-4 | `wal.go:147` | `ReplaySegment` 用 `O_RDWR` 打开，即使 `repair=false` 也需要写权限 | `repair=false` 用 `O_RDONLY`；只读校验/备份场景会用到 |
| P2-5 | `server.go:62-65` | SQL `listen` 失败时 `Start` 直接返回，但 http `Serve` 已起，listener 未关（进程退出无害，进程内重试/测试会泄漏） | `Start` 里失败路径统一 `defer`/清理已启动的 listener |
| P2-6 | `server.go:78` | `expvar.NewString("mini_crdb_started_at")` 每次 `Start` 都注册，同进程二次 `Start` 会 **panic**（duplicate expvar） | 移进 `init()` 或用 `sync.Once` |
| P2-7 | 仓库 | 无 CI（M0 未要求） | W2 加最小 CI：`build` + `vet` + `test -race` + `check-deps`，四步即可 |
| P2-8 | `Makefile:24-28` | `check-deps` 只查 `./cmd/mini-crdb` 的依赖链（正确）；W4 接入 Pebble oracle 后应补一条反向断言：`go list -deps -test ./pkg/lsm` **必须**含 pebble（否则 oracle 没真装上） | W4 一并加 |
| Nit | `docs/lsm-design.md` §3.4 | 表格缺 `len == 0` 行（代码有） | 补 |
| Nit | `docs/lsm-design.md` §6.2 | footer 读取"读文件尾 12B"，与 `footer_len(4B)+magic(8B)` 自洽；但没写 `footer_len` 的合理上界（读到垃圾 footer 时如何拒绝） | 加一句"`footer_len` 上限 64KB，超出即 `ErrSSTCorrupt`" |
| Nit | `cmd/` | `sql` 子命令在 M2 前直接报错，符合预期 | — |

## 3. 测试覆盖评估

现有 10 个测试覆盖了：段头/版本校验、round-trip、段号解析与列表、空段、尾部短头、尾部短 payload、尾部 crc 错、中间 crc 错（拒绝截断）、insane len、段号不复用。**87.9% 语句覆盖、关键损坏分支都有case**，对这个阶段属于很好的水平。

建议 W2 之前补 4 条（都对应上面的 P1/P2）：

1. `TestAppendShortWrite`（P1-1，注入短写/ENOSPC）；
2. `TestCreateSegmentDirSync`（P1-2，dir fsync 行为断言）；
3. `TestZeroFilledTail`（P1-3，把文件尾巴改写成 0x00，断言按选定策略处理）；
4. `TestReplayReadOnly`（P2-4，`repair=false` 在只读句柄上可跑）。

## 4. 做得好的地方（明确保留）

- **一个 Batch = 一条 record** 的原子性来源写对了，且 `Sync` 语义与架构文档 §4.3 一致；
- **损坏分级**（尾部截断 / 中间拒绝）比"一律忽略"或"一律崩溃"都更接近真实工程做法，而且**写了确定性规则表**（§3.4），这在教学项目里很少见；
- **`ErrWALCorrupt` 用 `%w` 包装并带 offset**，排障时直接能定位；
- **段号永不复用**已经用 `O_EXCL` 在代码层强制，并在测试里断言；
- **`-race` + 87.9% 覆盖 + gofmt/vet 干净**：W1 就把工程门禁立起来的收益会在 W2/W3 显现；
- 上一轮提的"改动前先复核事实"这次也体现在汇报里（两个 bug 都是测试抓出来的，且能具体到 `wal.go:174`）。

## 5. W2 开工前的 30 分钟清单

1. 修 P1-1（full-write + poisoning + 回退截断）——这是唯一一条"会被真实故障触发"的问题；
2. 修 P1-2（`CreateSegment` 后 dir fsync）并补进 §4 崩溃窗口表；
3. P1-3 至少先定策略（改判据 or 加 `--wal-repair`），并在 §3.4 补 `len == 0` 行；
4. 把上面 4 条测试加进去；
5. `make build test race lint check-deps` 全绿 + 一条 commit。
