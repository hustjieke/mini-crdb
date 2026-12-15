package lsm

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

func TestDBWriteRead(t *testing.T) {
	db, err := Open(t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if err := db.Put([]byte("a"), []byte("1")); err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("b"), []byte("2")); err != nil {
		t.Fatal(err)
	}
	if v, found, _ := db.Get([]byte("a")); !found || string(v) != "1" {
		t.Fatalf("get(a) = %q %v", v, found)
	}
	// 覆盖。
	if err := db.Put([]byte("b"), []byte("2x")); err != nil {
		t.Fatal(err)
	}
	if v, found, _ := db.Get([]byte("b")); !found || string(v) != "2x" {
		t.Fatalf("get(b) = %q %v", v, found)
	}
	// 删除：tombstone 与缺失同一 not found。
	if err := db.Delete([]byte("a")); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := db.Get([]byte("a")); found {
		t.Fatal("a should be deleted")
	}
	if _, found, _ := db.Get([]byte("missing")); found {
		t.Fatal("missing key must not be found")
	}
}

func TestDBBatchAtomicOneRecord(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}

	var b Batch
	b.Put([]byte("x"), []byte("1"))
	b.Put([]byte("y"), []byte("2"))
	b.Delete([]byte("z"))
	if err := db.Write(&b); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"x", "y"} {
		if _, found, _ := db.Get([]byte(k)); !found {
			t.Fatalf("%s lost", k)
		}
	}
	db.Close()

	// 一个 batch = 一条 WAL record，且重放解出的内容与写入一致。
	nums, err := ListSegments(dir)
	if err != nil || len(nums) != 1 {
		t.Fatalf("segments = %v, err = %v", nums, err)
	}
	path := filepath.Join(dir, SegmentFileName(nums[0]))
	var records int
	st, err := ReplaySegment(path, false, func(p []byte) error {
		records++
		got, err := DecodeBatch(p)
		if err != nil {
			return err
		}
		if got.Len() != 3 {
			t.Fatalf("batch entries = %d, want 3", got.Len())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if records != 1 || st.Records != 1 || st.Truncated {
		t.Fatalf("records = %d, stats: %+v", records, st)
	}
}

func TestDBConcurrentWriteRead(t *testing.T) {
	db, err := Open(t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	const writers, readers, perWriter = 8, 4, 100
	key := func(w, i int) []byte { return []byte(fmt.Sprintf("w%d-k%04d", w, i)) }
	val := func(w, i int) []byte { return []byte(fmt.Sprintf("val-%d-%04d", w, i)) }

	var wg sync.WaitGroup
	for r := 0; r < readers; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for w := 0; w < writers; w++ {
				for i := 0; i < perWriter; i++ {
					if v, found, _ := db.Get(key(w, i)); found && !bytes.Equal(v, val(w, i)) {
						t.Errorf("get(%s) = %q, want %q", key(w, i), v, val(w, i))
					}
				}
			}
		}()
	}
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				if err := db.Put(key(w, i), val(w, i)); err != nil {
					t.Errorf("put: %v", err)
					return
				}
			}
		}(w)
	}
	wg.Wait()

	// 写完后全部可读且值精确。
	for w := 0; w < writers; w++ {
		for i := 0; i < perWriter; i++ {
			v, found, _ := db.Get(key(w, i))
			if !found || !bytes.Equal(v, val(w, i)) {
				t.Fatalf("get(%s) = %q %v", key(w, i), v, found)
			}
		}
	}
}

func TestDBReopenNewSegment(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("k"), []byte("v")); err != nil {
		t.Fatal(err)
	}
	db.Close()

	// 重开：段号递增不复用（恢复重放见后续 issue）。
	db2, err := Open(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	nums, err := ListSegments(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(nums) != 2 || nums[0] != 1 || nums[1] != 2 {
		t.Fatalf("segments = %v, want [1 2]", nums)
	}
	if err := db2.Put([]byte("k2"), []byte("v2")); err != nil {
		t.Fatal(err)
	}
}

func TestDBSyncFailure(t *testing.T) {
	db, err := Open(t.TempDir(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// 注入 Sync 失败的 WAL writer（同包测试直接替换）。
	stub := &stubWalFile{}
	if err := writeSegmentHeader(stub); err != nil {
		t.Fatal(err)
	}
	stub.failSync = true
	db.mu.Lock()
	db.wal = &SegmentWriter{f: stub, off: walHeaderSize, syncedOff: walHeaderSize}
	db.mu.Unlock()

	if err := db.Put([]byte("k"), []byte("v")); err == nil {
		t.Fatal("expected sync failure")
	}
	// 未 ack 的写不可见。
	if _, found, _ := db.Get([]byte("k")); found {
		t.Fatal("failed batch must not be visible")
	}
	if !db.wal.Poisoned() {
		t.Fatal("wal should be poisoned after sync failure")
	}
	// record 已回退：stub 中只剩段头。
	if len(stub.data) != walHeaderSize {
		t.Fatalf("rollback failed: data len %d, want %d", len(stub.data), walHeaderSize)
	}
	// 后续写被拒绝（poisoned 轮换逻辑在后续 issue 接入）。
	if err := db.Put([]byte("k2"), []byte("v2")); !errors.Is(err, ErrWALPoisoned) {
		t.Fatalf("expected ErrWALPoisoned, got %v", err)
	}
}
