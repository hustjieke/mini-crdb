package lsm

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// WAL 段格式与损坏处理规则见 docs/lsm-design.md §3。
//
// 段头（6B）：magic(4B 'M','L','S','1') + version(2B LE)。
// record   ：len(4B LE) + crc32(Castagnoli)(4B LE) + payload。
// 一个 Batch 序列化为一条 record（原子性来源）。

const (
	walMagic0       = 'M'
	walMagic1       = 'L'
	walMagic2       = 'S'
	walMagic3       = '1'
	walVersion      = 1
	walHeaderSize   = 6
	recordHeaderLen = 8
	maxRecordSize   = 64 << 20 // 64MiB；超出即判定损坏
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// ErrWALCorrupt 表示 WAL 段出现不可恢复的损坏（段头非法或中间损坏），
// 调用方应拒绝启动。
var ErrWALCorrupt = errors.New("lsm: wal segment corrupt")

// SegmentWriter 向单个 WAL 段追加 record。不是并发安全的：
// 按设计（docs/lsm-design.md §5）由全局写锁串行使用。
type SegmentWriter struct {
	mu  sync.Mutex // 仅保护 Sync 与 Append 的交错；同一时刻只有一个写者
	f   *os.File
	off int64 // 当前写入偏移（含段头）
}

// SegmentFileName 返回段号对应的文件名（%06d.log，超出位宽自然扩展）。
func SegmentFileName(num uint64) string {
	return fmt.Sprintf("%06d.log", num)
}

// ParseSegmentNum 从文件名解析段号；非段文件返回 false。
func ParseSegmentNum(name string) (uint64, bool) {
	if !strings.HasSuffix(name, ".log") {
		return 0, false
	}
	num, err := strconv.ParseUint(strings.TrimSuffix(name, ".log"), 10, 64)
	if err != nil {
		return 0, false
	}
	return num, true
}

// ListSegments 返回目录下所有 WAL 段号（升序）。
func ListSegments(dir string) ([]uint64, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var nums []uint64
	for _, e := range entries {
		if num, ok := ParseSegmentNum(e.Name()); ok {
			nums = append(nums, num)
		}
	}
	sort.Slice(nums, func(i, j int) bool { return nums[i] < nums[j] })
	return nums, nil
}

// CreateSegment 创建新段（写入段头）。文件已存在则报错——段号永不复用。
func CreateSegment(dir string, num uint64) (*SegmentWriter, error) {
	path := filepath.Join(dir, SegmentFileName(num))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	var hdr [walHeaderSize]byte
	hdr[0], hdr[1], hdr[2], hdr[3] = walMagic0, walMagic1, walMagic2, walMagic3
	binary.LittleEndian.PutUint16(hdr[4:], walVersion)
	if _, err := f.Write(hdr[:]); err != nil {
		f.Close()
		return nil, err
	}
	return &SegmentWriter{f: f, off: walHeaderSize}, nil
}

// Append 追加一条 record（len + crc + payload）。payload 必须非空且 ≤ 64MiB。
func (w *SegmentWriter) Append(payload []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(payload) == 0 || len(payload) > maxRecordSize {
		return fmt.Errorf("lsm: invalid record size %d", len(payload))
	}
	var hdr [recordHeaderLen]byte
	binary.LittleEndian.PutUint32(hdr[0:4], uint32(len(payload)))
	binary.LittleEndian.PutUint32(hdr[4:8], crc32.Checksum(payload, castagnoli))
	if _, err := w.f.Write(hdr[:]); err != nil {
		return err
	}
	n, err := w.f.Write(payload)
	w.off += int64(recordHeaderLen + n)
	return err
}

// Sync 将已追加的内容落盘并 fsync。
func (w *SegmentWriter) Sync() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.f.Sync()
}

// Close 关闭段文件（不隐式 Sync；调用方自行保证）。
func (w *SegmentWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.f.Close()
}

// ReplayStats 描述一次段重放的结果。
type ReplayStats struct {
	Records    int64 // 成功重放的 record 数
	Truncated  bool  // 是否发生了尾部截断（torn write / 尾部损坏）
	GoodOffset int64 // 最后一条完好 record 的末尾偏移
}

// ReplaySegment 顺序解析段文件，对每个完好 record 调用 fn。
//
// 损坏处理（docs/lsm-design.md §3.4）：
//   - 段头非法 → ErrWALCorrupt；
//   - 尾部 torn write / 尾部损坏 → 告警并截断到 GoodOffset，返回成功；
//   - 中间损坏（len 超限、crc 不符且其后还有字节）→ ErrWALCorrupt。
//
// repair 为 true 时才实际截断文件；否则只上报。
func ReplaySegment(path string, repair bool, fn func(payload []byte) error) (ReplayStats, error) {
	var st ReplayStats
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return st, err
	}
	defer f.Close()

	var hdr [walHeaderSize]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return st, fmt.Errorf("%w: %s: header: %v", ErrWALCorrupt, path, err)
	}
	if hdr[0] != walMagic0 || hdr[1] != walMagic1 || hdr[2] != walMagic2 || hdr[3] != walMagic3 ||
		binary.LittleEndian.Uint16(hdr[4:]) != walVersion {
		return st, fmt.Errorf("%w: %s: bad magic/version", ErrWALCorrupt, path)
	}
	st.GoodOffset = walHeaderSize

	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return st, err
	}
	if _, err := f.Seek(walHeaderSize, io.SeekStart); err != nil {
		return st, err
	}

	for {
		off := st.GoodOffset
		var rh [recordHeaderLen]byte
		if _, err := io.ReadFull(f, rh[:]); err != nil {
			if off == size {
				// 恰好结束于 record 边界：正常 EOF，非损坏。
				return st, nil
			}
			// record 头短读：尾部 torn write。
			return truncateTail(f, path, off, size, repair, st)
		}
		length := binary.LittleEndian.Uint32(rh[0:4])
		crc := binary.LittleEndian.Uint32(rh[4:8])
		if length == 0 || length > maxRecordSize {
			// torn write 不会改写已写字节：len 非法是中间损坏。
			return st, fmt.Errorf("%w: %s: insane record length %d at offset %d", ErrWALCorrupt, path, length, off)
		}
		payload := make([]byte, length)
		if _, err := io.ReadFull(f, payload); err != nil {
			// payload 短读：尾部 torn write。
			return truncateTail(f, path, off, size, repair, st)
		}
		end := off + recordHeaderLen + int64(length)
		if crc32.Checksum(payload, castagnoli) != crc {
			if end == size {
				// 恰好结束于 EOF：尾部损坏。
				return truncateTail(f, path, off, size, repair, st)
			}
			return st, fmt.Errorf("%w: %s: crc mismatch at offset %d", ErrWALCorrupt, path, off)
		}
		if err := fn(payload); err != nil {
			return st, err
		}
		st.Records++
		st.GoodOffset = end
	}
}

// truncateTail 处理尾部损坏：截断（repair 时）并返回带 Truncated 标记的结果。
// off 为最后一条完好 record 的末尾偏移。
func truncateTail(
	f *os.File, path string, off, size int64, repair bool, st ReplayStats,
) (ReplayStats, error) {
	st.Truncated = true
	st.GoodOffset = off
	if off < size && repair {
		if err := f.Truncate(off); err != nil {
			return st, err
		}
	}
	return st, nil
}
