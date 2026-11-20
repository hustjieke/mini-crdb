# W1 修复评审（commit `51e2116`）

> 评审对象：`fix: 按 W1 代码评审修复 WAL 持久性/恢复边界（P1-1..P1-3）及 P2 若干`
> 前置评审：`docs/code-review-W1-2026-11-19.md`（对 `a77a303`）
> 结论：**P1 全部关闭，P2 关闭 8/8，可以进 W2。** 本轮新增 8 条 N-*（P2/P3 级，都不阻塞 W2，其中 N-1/N-3 建议在 W2/W3 顺手做）。

## 0. 我的独立核验

| 项 | 命令 | 结果 |
|---|---|---|
| 提交 / 工作区 | `git log -1`、`git status --porcelain` | `51e2116`，干净 |
| 测试数 | `go test -list '.*' ./pkg/lsm \| grep -c '^Test'` | **16**（汇报属实） |
| 全量 | `go test -race -count=1 ./...` | `pkg/lsm` ok 1.03s |
| 覆盖率 | `go test -cover ./pkg/lsm` | **86.4%**（较 87.9% 下降，是新增分支导致，正常） |
| 静态 | `go vet ./...`、`gofmt -l .` | 均干净 |
| 依赖门禁 | `make check-deps` | 目标存在、exit=0；`go list -deps` 无 pebble |
| CI | `.github/workflows/ci.yml` | build / vet / `test -race -count=1` / `check-deps` 四步齐 |
| 新测试逐个跑 | `go test -run 'TestAppendShortWrite\|TestCreateSegmentDirSync\|TestZeroFilledTail\|TestZeroFilledMiddle\|TestReplayReadOnly\|TestInsaneLen' -v` | 6 组全 PASS（`TestInsaneLen` 已拆成 Tail/Middle） |

> 一个自己踩的坑记在这里：我最初用 `Get-Content` 读 `Makefile` 看到乱码，曾在心里判成"编码坏了"；实际上 PS 5.1 的 `Get-Content` 默认按 ANSI 解码，服务器上 `file` + `cat -A` 复核确认**仓库文件是正常 UTF-8**、`check-deps:` 目标完好。以后读文件统一用 file 工具，这条教训和之前"grep 不到就断言文件不存在"是同一类错误。

## 1. P1 对账：3/3 关闭

| 项 | 我的核对 |
|---|---|
| P1-1 短写/poisoning | ✅ `wal.go:139-159`：header+payload 合成单 buffer → `writeFull` 循环；失败 `Truncate(w.off)` 回退 + `failed=true`；`walFile` 接口让 `TestAppendShortWrite` 注入"半写 + ENOSPC"并断言"回退到 goodOff、poisoned 拒写、段仍可重放且 rec1 完好"。这段是这轮改得最扎实的 |
| P1-2 建段 dir fsync | ✅ `wal.go:113-132`：写段头 → `f.Sync()` → `syncDir(dir)`；失败路径 Close。`TestCreateSegmentDirSync` 断言 syncDir 被调 1 次。§3.3/§4 崩溃窗口表已补"建段"行 |
| P1-3 零填充尾部 | ✅ 见下（你的判据比我的好） |

### 关于 P1-3：你的反驳成立，我原来的判据是错的

我建议的 `off+8 == size` 或 `off+8+len > size → 截断`，对零填充块确实不成立：零填充 4KB 尾巴上 `len == 0`，而 `off+8+0` 永远"装得下"，我的规则会掉进"insane len → 中间损坏"。你用**内容判据**（`len==0` 且其后全零 → 截断；有非零字节 → 拒启动）是对的，理由是决定性的：**全零区域不可能解析出合法 record（len=0 非法），所以截断在数学上不丢任何东西**。`TestZeroFilledTail` / `TestZeroFilledMiddle` / `TestInsaneLenTail` / `TestInsaneLenMiddle` 四个用例把两种尾部垃圾和两种中间损坏都分开了，判据可验证，我认为可以定稿。

### 关于 P2-1（尾部 crc 错不报错）：你的 fsync 前缀论证成立，我接受

你的论证链是对的：`Append` 顺序写 + commit 时 `Sync`，已 ack 的数据必在最后一次 fsync 的字节前缀内；fsync 成功的前缀崩溃后必须完好，否则是硬件/文件系统违约——那种情况下任何 WAL 规则都救不了。所以"EOF 处 crc 错"的 record 在崩溃语义下必然未 ack，自动截断不丢已 ack 数据；报错只会把一次普通崩溃变成"起不来"。

只补一句边界（不要求改）：这个论证覆盖**崩溃**，不覆盖**位腐**。位腐恰好打在最后一条 record 上时，字节层面和 torn write 不可区分，会连同"可能已 ack 的数据"一起被截断。所以 WARN 里带上"段号 / GoodOffset / 丢弃字节数"是必要的（你已写进 §3.4），建议再加两点低成本措施：

1. 这条日志用 **ERROR 级别**（会丢数据，只是未必 ack 过）；
2. 截断时在 `<data-dir>/logs/` 落一个 `wal-truncate-<seg>-<ts>.log` 标记文件——比翻日志可靠，事后审计/告警都能用。

## 2. P2 对账：8/8 关闭

截断后 fsync ✅（`wal.go:326`）；`off` 被回退逻辑真正用上 ✅；`repair=false` 走 `O_RDONLY` + `TestReplayReadOnly` ✅；server 失败路径关 http listener ✅（`server.go:66-70`）；expvar 改包级注册 ✅（`server.go:20`）；CI 四步 ✅；Makefile W4 反向断言 TODO ✅；两处文档 Nit（§3.4 `len==0` 行、§6.2 `footer_len` 上限 64KB）✅。

## 3. 本轮新发现（都不阻塞 W2）

| 编号 | 级别 | 位置 | 问题 | 建议 |
|---|---|---|---|---|
| N-1 | P2 | `wal.go:54,142-144` | **poisoning 没有对外可判定的信号**：`failed` 私有、无 `ErrWALPoisoned` 哨兵、无 `Poisoned()`。W2 的"Append 出错 → 轮换新段"逻辑只能把所有错误一视同仁，也没法在测试里断言 writer 状态 | 加 `var ErrWALPoisoned = errors.New("lsm: wal writer poisoned")` 并用 `%w` 包装返回；加 `func (w *SegmentWriter) Poisoned() bool`；测试里 `errors.Is` 断言 |
| N-2 | P2 | `wal.go:113-132` | `CreateSegment` 在 `syncDir` 失败时只 `Close()`，**残留半成品文件**；若调用方没推进段号就重试，会撞 `O_EXCL` 的 `EEXIST`，变成永久失败 | 失败路径 `os.Remove(path)`（best-effort）；并在 §3.3 写明"轮换失败时调用方必须推进或回收段号，不得复用" |
| N-3 | P2（前瞻） | `wal.go:280-285` | crc 不符时只在 `end == size` 判尾部截断；若 W2/W3 为写入性能引入 **preallocation**（fallocate/预扩展），崩溃后会留下"record 之后是零填充、但文件更大"的形态 → 当前规则判**中间损坏** → 拒绝启动 | crc 不符且 `end != size` 时，从 `end` 起再调一次 `allZeroToEOF`，全零则按尾部截断。安全性同 `len==0` 的论证，成本一句 |
| N-4 | P3 | `wal_test.go:382-400` | `TestCreateSegmentDirSync` 用包级变量替换 `syncDir`；本包以后加 `t.Parallel()` 会在 `-race` 下报 data race | 改成依赖注入（`newSegmentWriter(..., dirSync)`），或在测试文件头注明"本包禁止 parallel" |
| N-5 | P3 | `.github/workflows/ci.yml` | CI 没查格式 | 加一行 `test -z "$(gofmt -l .)"`（本地已 0 文件，无摩擦） |
| N-6 | P3 | `pkg/server` | 无 Go 测试，"启动空服务"仍靠手工烟测 | 加 `TestStartStop`：`:0` 端口 + `t.TempDir()`，断言 `/debug/vars` 可达、`Stop` 幂等；把烟测固化成 CI 能跑的东西（M1 起 server 会承载更多装配逻辑，收益更大） |
| N-7 | P3 | `wal.go:296-312` | `allZeroToEOF` 无扫描上限，对超大/预分配文件是 O(size) 读 | 加 4MiB 上限，超过按"中间损坏"保守处理 |
| N-8 | P3 | `wal_test.go:318-333` | stub 只覆盖"半写 + err"；`writeFull` 的"`n>0` 且 `err==nil` 继续写剩余"与"`n==0` → `io.ErrShortWrite`"两条分支没测 | 扩两个 stub 变体，各一条断言 |

## 4. W2 开工提醒（三条，都和你即将写的代码直接相关）

1. **轮换路径**：poisoned 之后必须"开新段 + 把 memtable 轮转"，别在原段上继续写（`O_EXCL` 也保证了号不复用）。带上 N-1 的哨兵后，轮换逻辑才能写出确定性的分支测试。
2. **目录 fsync 的覆盖面**：这轮补的是"建段"。W2/W3 还会新建 `immutable` 队列/新 SST/临时文件 rename，凡是"新文件出现"的路径都要 `fsync(dir)`——建议在 §4 崩溃窗口表里把它列成一张"每个新文件创建点"的清单，实现时逐项对。
3. **`-race` 从 W2 起就是门禁**：无锁跳表 + 原子切换是回归高发区，CI 已经跑 `-race`，提交前本地也跑一遍（`make race`）。

## 5. 结论

P1（WAL 持久性三条）已闭环，P2 八条全清，设计文档升到 v1.1 且变更记录、§9 测试映射（16 个测试）都同步了——这一轮的修复质量比 W1 本身更高：**没有为了"关单"改措辞，而是改了判据、补了论证、加了用例**。

N-1/N-2/N-3 建议在 W2 内顺手做掉（各 20 行以内），N-4~N-8 归到 W3/W4 的清理项。可以进 W2：memtable 无锁跳表 + WAL 水位落地 + 写停顿。
