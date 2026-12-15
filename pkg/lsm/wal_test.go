package lsm

// 注意：本包测试禁止使用 t.Parallel()——syncDir 等包级变量会被测试替换。

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func replayAll(t *testing.T, path string, repair bool) ([][]byte, ReplayStats, error) {
	t.Helper()
	var got [][]byte
	st, err := ReplaySegment(path, repair, func(p []byte) error {
		got = append(got, append([]byte(nil), p...))
		return nil
	})
	return got, st, err
}

func writeRecords(t *testing.T, dir string, num uint64, payloads ...[]byte) string {
	t.Helper()
	w, err := CreateSegment(dir, num)
	if err != nil {
		t.Fatalf("CreateSegment: %v", err)
	}
	for _, p := range payloads {
		if err := w.Append(p); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	if err := w.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return filepath.Join(dir, SegmentFileName(num))
}

// appendRaw 在文件末尾直接追加原始字节（制造 torn write / 损坏）。
func appendRaw(t *testing.T, path string, b []byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer f.Close()
	if _, err := f.Write(b); err != nil {
		t.Fatalf("append raw: %v", err)
	}
	if err := f.Sync(); err != nil {
		t.Fatalf("sync: %v", err)
	}
}

func rawRecord(t *testing.T, payload []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	var hdr [recordHeaderLen]byte
	binary.LittleEndian.PutUint32(hdr[0:4], uint32(len(payload)))
	binary.LittleEndian.PutUint32(hdr[4:8], crc32.Checksum(payload, castagnoli))
	buf.Write(hdr[:])
	buf.Write(payload)
	return buf.Bytes()
}

func TestSegmentHeader(t *testing.T) {
	dir := t.TempDir()
	path := writeRecords(t, dir, 1, []byte("a"))

	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var hdr [walHeaderSize]byte
	if _, err := f.ReadAt(hdr[:], 0); err != nil {
		t.Fatal(err)
	}
	if hdr[0] != 'M' || hdr[1] != 'L' || hdr[2] != 'S' || hdr[3] != '1' {
		t.Fatalf("bad magic: %q", hdr[:4])
	}
	if v := binary.LittleEndian.Uint16(hdr[4:]); v != walVersion {
		t.Fatalf("bad version: %d", v)
	}

	// 破坏 magic：应拒绝启动（ErrWALCorrupt）。
	if _, err := f.WriteAt([]byte{'X'}, 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := replayAll(t, path, true); !errors.Is(err, ErrWALCorrupt) {
		t.Fatalf("expected ErrWALCorrupt, got %v", err)
	}
}

func TestAppendReplayRoundtrip(t *testing.T) {
	dir := t.TempDir()
	payloads := [][]byte{
		[]byte("hello"),
		[]byte(""),
		bytes.Repeat([]byte("x"), 1000),
		{0x00, 0x01, 0xff},
	}
	// 空 payload 非法，单独断言（用独立段号，避免与下面重复创建）。
	w, err := CreateSegment(dir, 7)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Append([]byte("")); err == nil {
		t.Fatal("empty payload should be rejected")
	}
	w.Close()

	path := writeRecords(t, dir, 8, payloads[0], payloads[2], payloads[3])
	got, st, err := replayAll(t, path, false)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if st.Truncated {
		t.Fatal("unexpected truncation")
	}
	want := [][]byte{payloads[0], payloads[2], payloads[3]}
	if len(got) != len(want) || st.Records != int64(len(want)) {
		t.Fatalf("got %d records, want %d", len(got), len(want))
	}
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Fatalf("record %d mismatch", i)
		}
	}
}

func TestCreateSegmentExists(t *testing.T) {
	dir := t.TempDir()
	writeRecords(t, dir, 3, []byte("a"))
	if _, err := CreateSegment(dir, 3); err == nil {
		t.Fatal("re-creating an existing segment must fail (段号永不复用)")
	}
}

func TestSegmentNumAndList(t *testing.T) {
	dir := t.TempDir()
	writeRecords(t, dir, 1, []byte("a"))
	writeRecords(t, dir, 20, []byte("b"))
	writeRecords(t, dir, 3, []byte("c"))

	nums, err := ListSegments(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := []uint64{1, 3, 20}
	if len(nums) != len(want) {
		t.Fatalf("got %v, want %v", nums, want)
	}
	for i := range want {
		if nums[i] != want[i] {
			t.Fatalf("got %v, want %v", nums, want)
		}
	}
	if n, ok := ParseSegmentNum("000042.log"); !ok || n != 42 {
		t.Fatalf("ParseSegmentNum: %d %v", n, ok)
	}
	if _, ok := ParseSegmentNum("L0-000001.sst"); ok {
		t.Fatal("sst file should not parse as wal segment")
	}
}

func TestTornTailShortHeader(t *testing.T) {
	dir := t.TempDir()
	path := writeRecords(t, dir, 1, []byte("rec1"), []byte("rec2"))
	// 追加 3 字节（不足 record 头 8B）：尾部 torn write。
	appendRaw(t, path, []byte{0x01, 0x02, 0x03})

	got, st, err := replayAll(t, path, true)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if !st.Truncated || st.Records != 2 {
		t.Fatalf("stats: %+v", st)
	}
	if len(got) != 2 || string(got[1]) != "rec2" {
		t.Fatalf("got %q", got)
	}
	// repair=true：文件应被截断到 GoodOffset。
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() != st.GoodOffset {
		t.Fatalf("file size %d != GoodOffset %d", fi.Size(), st.GoodOffset)
	}
}

func TestTornTailShortPayload(t *testing.T) {
	dir := t.TempDir()
	path := writeRecords(t, dir, 1, []byte("rec1"))
	// 完整 record 头（len=100）+ 只写 10 字节 payload：尾部 torn write。
	rec := rawRecord(t, bytes.Repeat([]byte("y"), 100))
	appendRaw(t, path, rec[:recordHeaderLen+10])

	got, st, err := replayAll(t, path, true)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if !st.Truncated || st.Records != 1 || len(got) != 1 {
		t.Fatalf("stats: %+v, got %d records", st, len(got))
	}
}

func TestBadCRCLastRecord(t *testing.T) {
	dir := t.TempDir()
	path := writeRecords(t, dir, 1, []byte("rec1"), []byte("rec2"))
	// 损坏最后一条 record 的 payload 最后一字节（位于 EOF，属尾部损坏）。
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	fi, _ := f.Stat()
	if _, err := f.WriteAt([]byte{0x00}, fi.Size()-1); err != nil {
		t.Fatal(err)
	}
	f.Close()

	got, st, err := replayAll(t, path, true)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if !st.Truncated || st.Records != 1 || len(got) != 1 || string(got[0]) != "rec1" {
		t.Fatalf("stats: %+v, got %q", st, got)
	}
}

func TestBadCRCMiddle(t *testing.T) {
	dir := t.TempDir()
	path := writeRecords(t, dir, 1, []byte("rec1"), []byte("rec2"), []byte("rec3"))
	// 损坏第一条 record 的 payload（其后还有完好 record：中间损坏，拒绝启动）。
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte{0x00}, walHeaderSize+recordHeaderLen); err != nil {
		t.Fatal(err)
	}
	f.Close()

	if _, _, err := replayAll(t, path, true); !errors.Is(err, ErrWALCorrupt) {
		t.Fatalf("expected ErrWALCorrupt, got %v", err)
	}
	// repair=true 也不允许截断中间：文件大小不变。
	fi, _ := os.Stat(path)
	want := int64(walHeaderSize) + int64(len(rawRecord(t, []byte("rec1")))) +
		int64(len(rawRecord(t, []byte("rec2")))) + int64(len(rawRecord(t, []byte("rec3"))))
	if fi.Size() != want {
		t.Fatalf("file size %d != %d (middle corruption must not truncate)", fi.Size(), want)
	}
}

func TestInsaneLenTail(t *testing.T) {
	dir := t.TempDir()
	path := writeRecords(t, dir, 1, []byte("rec1"))
	// len = 1<<30（>64MiB）且 record 声称范围超出 EOF：尾部垃圾 → 截断。
	var hdr [recordHeaderLen]byte
	binary.LittleEndian.PutUint32(hdr[0:4], 1<<30)
	appendRaw(t, path, hdr[:])

	got, st, err := replayAll(t, path, true)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if !st.Truncated || st.Records != 1 || len(got) != 1 || string(got[0]) != "rec1" {
		t.Fatalf("stats: %+v, got %q", st, got)
	}
}

func TestInsaneLenMiddle(t *testing.T) {
	dir := t.TempDir()
	path := writeRecords(t, dir, 1, []byte("rec1"))
	// len 超限且其后"还有足够字节"（稀疏扩展文件）：中间损坏 → 拒绝启动。
	var hdr [recordHeaderLen]byte
	binary.LittleEndian.PutUint32(hdr[0:4], maxRecordSize+1)
	appendRaw(t, path, hdr[:])
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(fi.Size() + maxRecordSize + 1); err != nil {
		t.Fatal(err)
	}
	f.Close()

	if _, _, err := replayAll(t, path, true); !errors.Is(err, ErrWALCorrupt) {
		t.Fatalf("expected ErrWALCorrupt, got %v", err)
	}
}

func TestEmptySegment(t *testing.T) {
	dir := t.TempDir()
	path := writeRecords(t, dir, 1)
	got, st, err := replayAll(t, path, false)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if st.Records != 0 || st.Truncated || len(got) != 0 {
		t.Fatalf("stats: %+v", st)
	}
	if st.GoodOffset != walHeaderSize {
		t.Fatalf("GoodOffset = %d, want %d", st.GoodOffset, walHeaderSize)
	}
}

// stubWalFile 注入写故障的 walFile 实现。
type stubWalFile struct {
	data     []byte
	failNext bool // 下一次 Write 短写并返回 ENOSPC 形态错误
	failSync bool // 下一次 Sync 返回 EIO 形态错误
}

func (s *stubWalFile) Write(p []byte) (int, error) {
	if s.failNext {
		s.failNext = false
		n := len(p) / 2
		s.data = append(s.data, p[:n]...)
		return n, errors.New("no space left on device")
	}
	s.data = append(s.data, p...)
	return len(p), nil
}

func (s *stubWalFile) Sync() error {
	if s.failSync {
		s.failSync = false
		return errors.New("input/output error")
	}
	return nil
}

func (s *stubWalFile) Truncate(size int64) error {
	s.data = s.data[:size]
	return nil
}

func (s *stubWalFile) Close() error { return nil }

func TestAppendShortWrite(t *testing.T) {
	stub := &stubWalFile{}
	if err := writeSegmentHeader(stub); err != nil {
		t.Fatal(err)
	}
	w := &SegmentWriter{f: stub, off: walHeaderSize}
	if err := w.Append([]byte("rec1")); err != nil {
		t.Fatal(err)
	}
	goodOff := w.off

	// 第二次 Append 遭遇 ENOSPC 短写：应报错并回退截断到起点。
	stub.failNext = true
	if err := w.Append([]byte("rec2")); err == nil {
		t.Fatal("expected write failure")
	}
	if int64(len(stub.data)) != goodOff {
		t.Fatalf("rollback: data len %d, want %d", len(stub.data), goodOff)
	}
	// writer 已 poisoned：后续 Append 一律报 ErrWALPoisoned。
	if !w.Poisoned() {
		t.Fatal("writer should report Poisoned()")
	}
	if err := w.Append([]byte("rec3")); !errors.Is(err, ErrWALPoisoned) {
		t.Fatalf("poisoned writer must reject Append with ErrWALPoisoned, got %v", err)
	}
	// 段保持可重放：rec1 完好，无截断标记、无 ErrWALCorrupt。
	dir := t.TempDir()
	path := filepath.Join(dir, SegmentFileName(1))
	if err := os.WriteFile(path, stub.data, 0o644); err != nil {
		t.Fatal(err)
	}
	got, st, err := replayAll(t, path, false)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if st.Truncated || st.Records != 1 || len(got) != 1 || string(got[0]) != "rec1" {
		t.Fatalf("stats: %+v, got %q", st, got)
	}
}

func TestCreateSegmentDirSync(t *testing.T) {
	dir := t.TempDir()
	calls := 0
	orig := syncDir
	syncDir = func(d string) error {
		calls++
		return orig(d)
	}
	defer func() { syncDir = orig }()

	w, err := CreateSegment(dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	w.Close()
	if calls != 1 {
		t.Fatalf("syncDir called %d times, want 1", calls)
	}
}

func TestZeroFilledTail(t *testing.T) {
	dir := t.TempDir()
	path := writeRecords(t, dir, 1, []byte("rec1"), []byte("rec2"))
	// 崩溃留下的零填充块（未写落的 extent 读为 0）：截断。
	appendRaw(t, path, make([]byte, 4096))

	got, st, err := replayAll(t, path, true)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if !st.Truncated || st.Records != 2 || len(got) != 2 {
		t.Fatalf("stats: %+v, got %d records", st, len(got))
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() != st.GoodOffset {
		t.Fatalf("file size %d != GoodOffset %d", fi.Size(), st.GoodOffset)
	}
}

func TestZeroFilledMiddle(t *testing.T) {
	dir := t.TempDir()
	path := writeRecords(t, dir, 1, []byte("rec1"))
	// 零区域后面还跟着非零字节：中间损坏，拒绝启动。
	appendRaw(t, path, make([]byte, 16))
	appendRaw(t, path, rawRecord(t, []byte("rec2")))

	if _, _, err := replayAll(t, path, true); !errors.Is(err, ErrWALCorrupt) {
		t.Fatalf("expected ErrWALCorrupt, got %v", err)
	}
}

func TestReplayReadOnly(t *testing.T) {
	dir := t.TempDir()
	path := writeRecords(t, dir, 1, []byte("rec1"))
	// repair=false 不需要写权限。
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
	got, st, err := replayAll(t, path, false)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if st.Records != 1 || st.Truncated || len(got) != 1 {
		t.Fatalf("stats: %+v", st)
	}
}

func TestBadCRCZeroTail(t *testing.T) {
	dir := t.TempDir()
	path := writeRecords(t, dir, 1, []byte("rec1"), []byte("rec2"))
	// 损坏 rec2 的 payload，再追加全零区域（preallocation 崩溃形态）：
	// crc 不符 + 其后全零 → 尾部截断，而非中间损坏。
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte{0x00}, fi.Size()-1); err != nil {
		t.Fatal(err)
	}
	f.Close()
	appendRaw(t, path, make([]byte, 4096))

	got, st, err := replayAll(t, path, true)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if !st.Truncated || st.Records != 1 || len(got) != 1 || string(got[0]) != "rec1" {
		t.Fatalf("stats: %+v, got %q", st, got)
	}
}

// chunkWriter 每次最多写 max 字节且返回 err==nil：测试 writeFull 的续写分支。
type chunkWriter struct {
	max  int
	data []byte
}

func (c *chunkWriter) Write(p []byte) (int, error) {
	if len(p) > c.max {
		p = p[:c.max]
	}
	c.data = append(c.data, p...)
	return len(p), nil
}

type zeroWriter struct{}

func (z *zeroWriter) Write(p []byte) (int, error) { return 0, nil }

func TestWriteFull(t *testing.T) {
	// n>0 且 err==nil 的短写：循环续写到全部落盘。
	cw := &chunkWriter{max: 3}
	if err := writeFull(cw, []byte("abcdefg")); err != nil {
		t.Fatalf("writeFull: %v", err)
	}
	if string(cw.data) != "abcdefg" {
		t.Fatalf("data = %q", cw.data)
	}
	// n==0 且 err==nil：io.ErrShortWrite。
	if err := writeFull(&zeroWriter{}, []byte("a")); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("expected io.ErrShortWrite, got %v", err)
	}
}

func TestSyncFailureRollback(t *testing.T) {
	stub := &stubWalFile{}
	if err := writeSegmentHeader(stub); err != nil {
		t.Fatal(err)
	}
	w := &SegmentWriter{f: stub, off: walHeaderSize, syncedOff: walHeaderSize}
	if err := w.Append([]byte("rec1")); err != nil {
		t.Fatal(err)
	}
	if err := w.Sync(); err != nil {
		t.Fatal(err)
	}
	goodOff := w.off

	// 第二次 Append 成功但 Sync 失败：record 必须回退到 syncedOff，writer poisoned。
	if err := w.Append([]byte("rec2")); err != nil {
		t.Fatal(err)
	}
	stub.failSync = true
	if err := w.Sync(); err == nil {
		t.Fatal("expected sync failure")
	}
	if int64(len(stub.data)) != goodOff {
		t.Fatalf("rollback: data len %d, want %d", len(stub.data), goodOff)
	}
	if !w.Poisoned() {
		t.Fatal("writer should be poisoned")
	}
	if err := w.Append([]byte("rec3")); !errors.Is(err, ErrWALPoisoned) {
		t.Fatalf("expected ErrWALPoisoned, got %v", err)
	}
	if err := w.Sync(); !errors.Is(err, ErrWALPoisoned) {
		t.Fatalf("expected ErrWALPoisoned, got %v", err)
	}
	// 段保持可重放：只有 rec1，无截断标记。
	dir := t.TempDir()
	path := filepath.Join(dir, SegmentFileName(1))
	if err := os.WriteFile(path, stub.data, 0o644); err != nil {
		t.Fatal(err)
	}
	got, st, err := replayAll(t, path, false)
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if st.Truncated || st.Records != 1 || len(got) != 1 || string(got[0]) != "rec1" {
		t.Fatalf("stats: %+v, got %q", st, got)
	}
}
