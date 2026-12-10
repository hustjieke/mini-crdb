package lsm

import (
	"bytes"
	"fmt"
	"sync"
	"testing"
)

func TestSkiplistInsertGet(t *testing.T) {
	s := newSkiplist(bytes.Compare)
	if n := s.findGE([]byte("a")); n != nil {
		t.Fatal("empty list should find nothing")
	}
	s.insert([]byte("b"), skiplistValue{op: OpPut, value: []byte("2")})
	s.insert([]byte("a"), skiplistValue{op: OpPut, value: []byte("1")})
	s.insert([]byte("c"), skiplistValue{op: OpPut, value: []byte("3")})

	n := s.findGE([]byte("a"))
	if n == nil || string(n.key) != "a" {
		t.Fatalf("findGE(a) = %v", n)
	}
	// findGE 语义：第一个 >= key 的节点。
	if n := s.findGE([]byte("ab")); n == nil || string(n.key) != "b" {
		t.Fatalf("findGE(ab) should land on b, got %v", n)
	}
	if n := s.findGE([]byte("z")); n != nil {
		t.Fatal("findGE(z) should be nil")
	}
	// 覆盖：返回旧值，读到新值。
	old, replaced := s.insert([]byte("b"), skiplistValue{op: OpPut, value: []byte("2x")})
	if !replaced || string(old.value) != "2" {
		t.Fatalf("overwrite: old=%q replaced=%v", old.value, replaced)
	}
	if v := s.findGE([]byte("b")).value.Load(); string(v.value) != "2x" {
		t.Fatalf("after overwrite: %q", v.value)
	}
}

func TestSkiplistOrderedIteration(t *testing.T) {
	s := newSkiplist(bytes.Compare)
	for _, k := range []string{"m", "a", "z", "b", "y", "c", "x"} {
		s.insert([]byte(k), skiplistValue{op: OpPut, value: []byte(k)})
	}
	var got []string
	for n := s.head.next[0].Load(); n != nil; n = n.next[0].Load() {
		got = append(got, string(n.key))
	}
	want := []string{"a", "b", "c", "m", "x", "y", "z"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestSkiplistConcurrentReadWrite(t *testing.T) {
	m := newMemtable(bytes.Compare)
	const n = 2000
	key := func(i int) []byte { return []byte(fmt.Sprintf("k%06d", i)) }
	val := func(i int) []byte { return []byte(fmt.Sprintf("v-%06d", i)) }
	var wg sync.WaitGroup
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < n; i++ {
				// 读到的必须是该 key 自己的精确值，stale/torn 立即暴露。
				if v, found := m.get(key(i)); found && !bytes.Equal(v, val(i)) {
					t.Errorf("get(%s) = %q, want %q", key(i), v, val(i))
				}
			}
		}()
	}
	// 单写者。
	for i := 0; i < n; i++ {
		var b Batch
		b.Put(key(i), val(i))
		m.apply(&b)
	}
	wg.Wait()
	// 写完后全部可读。
	for i := 0; i < n; i++ {
		if _, found := m.get(key(i)); !found {
			t.Fatalf("%s lost", key(i))
		}
	}
}
