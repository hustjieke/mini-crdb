package lsm

import (
	"bytes"
	"testing"
)

func TestMemtableApplyGet(t *testing.T) {
	m := newMemtable(bytes.Compare)
	var b Batch
	b.Put([]byte("a"), []byte("1"))
	b.Put([]byte("b"), []byte("2"))
	b.Delete([]byte("c")) // 删除不存在的 key：tombstone 照常写入
	m.apply(&b)

	if v, found := m.get([]byte("a")); !found || string(v) != "1" {
		t.Fatalf("get(a) = %q %v", v, found)
	}
	if _, found := m.get([]byte("c")); found {
		t.Fatal("deleted key must not be found")
	}
	if _, found := m.get([]byte("missing")); found {
		t.Fatal("missing key must not be found")
	}

	// 覆盖 + 删除已存在的 key。
	var b2 Batch
	b2.Put([]byte("a"), []byte("1x"))
	b2.Delete([]byte("b"))
	m.apply(&b2)
	if v, found := m.get([]byte("a")); !found || string(v) != "1x" {
		t.Fatalf("get(a) = %q %v", v, found)
	}
	if _, found := m.get([]byte("b")); found {
		t.Fatal("b should be tombstoned")
	}
}

func TestMemtableSize(t *testing.T) {
	m := newMemtable(bytes.Compare)
	var b Batch
	b.Put([]byte("aa"), []byte("111"))   // +5
	b.Put([]byte("bb"), []byte("22222")) // +7
	b.Delete([]byte("cc"))               // +2
	m.apply(&b)
	if got := m.approximateSize(); got != 14 {
		t.Fatalf("size = %d, want 14", got)
	}
	var b2 Batch
	b2.Put([]byte("aa"), []byte("1")) // 覆盖：value 3→1，-2
	b2.Delete([]byte("bb"))           // 覆盖为 tombstone：value 5→0，-5
	m.apply(&b2)
	if got := m.approximateSize(); got != 7 {
		t.Fatalf("size = %d, want 7", got)
	}
}

func TestMemtableIterator(t *testing.T) {
	m := newMemtable(bytes.Compare)
	var b Batch
	b.Put([]byte("b"), []byte("2"))
	b.Put([]byte("a"), []byte("1"))
	b.Delete([]byte("c"))
	m.apply(&b)

	var keys []string
	it := m.iterator()
	for ; it.valid(); it.next() {
		keys = append(keys, string(it.key()))
	}
	want := []string{"a", "b", "c"} // tombstone 也在遍历中（flush 需要）
	if len(keys) != len(want) {
		t.Fatalf("got %v, want %v", keys, want)
	}
	for i := range want {
		if keys[i] != want[i] {
			t.Fatalf("got %v, want %v", keys, want)
		}
	}
	// entry 暴露 op。
	it = m.iterator()
	it.next() // b
	it.next() // c
	if op, _ := it.entry(); op != OpDelete {
		t.Fatalf("c op = %d", op)
	}
}
