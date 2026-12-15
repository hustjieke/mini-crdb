package lsm

import (
	"bytes"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
)

// Options 是 DB 的配置。
type Options struct {
	// Comparator 是全 LSM 唯一排序依据（§2）；nil 用 bytes.Compare。
	// W2 原始字节 key，W3 换 MVCC 比较器。
	Comparator func(a, b []byte) int
}

// DB 是 mini-LSM 的对外句柄：WAL + memtable。
// 并发模型（docs/lsm-design.md §5）：写路径全局写锁串行化
// （序列化 batch → WAL Append → Sync → memtable 插入）；读路径无锁。
type DB struct {
	// dir 与 cmp 供后续 issue 使用：恢复（列段重放）、
	// 轮转（newMemtable(cmp) 建新 active/immutable）。
	dir string
	cmp func(a, b []byte) int

	mu  sync.Mutex
	wal *SegmentWriter
	mem atomic.Pointer[memtable] // active memtable；后续轮转时原子替换
}

// Open 打开 DB：在 dir（WAL 段目录）中开启新段，
// 段号 = max(现存段号)+1（永不复用）。
// 本 issue 不含 WAL 恢复——历史段数据暂不可见，重放在后续 issue 接入。
func Open(dir string, opts Options) (*DB, error) {
	if opts.Comparator == nil {
		opts.Comparator = bytes.Compare
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	nums, err := ListSegments(dir)
	if err != nil {
		return nil, err
	}
	var maxNum uint64
	if len(nums) > 0 {
		maxNum = nums[len(nums)-1]
	}
	w, err := CreateSegment(dir, maxNum+1)
	if err != nil {
		return nil, err
	}
	db := &DB{dir: dir, cmp: opts.Comparator, wal: w}
	db.mem.Store(newMemtable(opts.Comparator))
	return db, nil
}

// Close 关闭 DB（幂等）。已 commit 的写均已 Sync，无需额外落盘。
func (db *DB) Close() error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.wal == nil {
		return nil
	}
	err := db.wal.Close()
	db.wal = nil
	return err
}

// Write 原子提交一个 batch（一个 batch = 一条 WAL record，§3.3）。
// commit 路径（§5）：序列化 → WAL Append → Sync → memtable 插入。
// Sync 成功才应用 memtable：未 ack 的写对读不可见。
// Append 失败时本 issue 直接返回错误（poisoned 轮换见后续 issue）。
func (db *DB) Write(b *Batch) error {
	payload, err := b.Encode()
	if err != nil {
		return err
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.wal == nil {
		return fmt.Errorf("lsm: db closed")
	}
	if err := db.wal.Append(payload); err != nil {
		return err
	}
	if err := db.wal.Sync(); err != nil {
		return err
	}
	db.mem.Load().apply(b)
	return nil
}

// Put 写入单个 key/value。
func (db *DB) Put(key, value []byte) error {
	var b Batch
	b.Put(key, value)
	return db.Write(&b)
}

// Delete 删除 key（写 tombstone）。
func (db *DB) Delete(key []byte) error {
	var b Batch
	b.Delete(key)
	return db.Write(&b)
}

// Get 读取 key；tombstone 与缺失同一 not found（§5）。读路径无锁。
// 当前只查 active memtable（immutable 合并读随后续轮转 issue 接入）。
func (db *DB) Get(key []byte) ([]byte, bool, error) {
	v, found := db.mem.Load().get(key)
	return v, found, nil
}
