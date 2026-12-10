package lsm

// memtable 是基于无锁跳表的内存表（docs/lsm-design.md §5）。
// 写路径由全局写锁串行（单写者），读路径无锁。
type memtable struct {
	list *skiplist
	size int64 // Σ(len(key)+len(value))，live entries，仅写者访问
}

// newMemtable 构造 memtable。比较器由调用方注入：
// W2 传 bytes.Compare 占位，W3 换 MVCC 比较器（§5，全 LSM 唯一排序依据）。
func newMemtable(cmp func(a, b []byte) int) *memtable {
	return &memtable{list: newSkiplist(cmp)}
}

// apply 把 batch 的 entries 应用进 memtable（仅写者调用）。
// key/value 由 skiplist.insert 拷贝进 memtable，与 batch 底层 buffer 脱钩。
func (m *memtable) apply(b *Batch) {
	for _, e := range b.Entries {
		old, replaced := m.list.insert(e.Key, skiplistValue{op: e.Op, value: e.Value})
		if replaced {
			m.size += int64(len(e.Value) - len(old.value))
		} else {
			m.size += int64(len(e.Key) + len(e.Value))
		}
	}
}

// get 查找 key：tombstone 与缺失同一 not found（§5）。
// 返回的 value 是拷贝。
func (m *memtable) get(key []byte) ([]byte, bool) {
	n := m.list.findGE(key)
	if n == nil || m.list.cmp(n.key, key) != 0 {
		return nil, false
	}
	v := n.value.Load()
	if v.op == OpDelete {
		return nil, false
	}
	return append([]byte(nil), v.value...), true
}

// approximateSize 返回 §5 大小口径 Σ(len(key)+len(value))
// （近似值，仅用于轮转阈值与测试）。
func (m *memtable) approximateSize() int64 { return m.size }

// memtableIterator 按比较器序遍历 memtable（含 tombstone，flush 需要）。
type memtableIterator struct {
	n *skiplistNode
}

func (m *memtable) iterator() *memtableIterator {
	return &memtableIterator{n: m.list.head.next[0].Load()}
}

func (it *memtableIterator) valid() bool { return it.n != nil }

func (it *memtableIterator) next() { it.n = it.n.next[0].Load() }

func (it *memtableIterator) key() []byte { return it.n.key }

// entry 返回当前节点的 op 与 value。value 与 node 共享底层内存，
// 只读勿改（get 返回拷贝；iterator 面向 flush 的只读零拷贝场景）。
func (it *memtableIterator) entry() (Op, []byte) {
	v := it.n.value.Load()
	return v.op, v.value
}
