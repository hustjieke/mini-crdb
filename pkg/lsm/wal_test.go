package lsm

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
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

func TestInsaneLen(t *testing.T) {
	dir := t.TempDir()
	path := writeRecords(t, dir, 1, []byte("rec1"))
	// len = 1<<30（>64MiB）：中间损坏。
	var hdr [recordHeaderLen]byte
	binary.LittleEndian.PutUint32(hdr[0:4], 1<<30)
	appendRaw(t, path, hdr[:])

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
