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

// ErrWALPoisoned 表示 writer 因前一次写失败而报废（段已回退截断、保持可重放），
// 调用方必须轮换新段，不得在原段上继续写（见 docs/lsm-design.md §3.3）。
var ErrWALPoisoned = errors.New("lsm: wal writer poisoned")

// walFile 抽象 *os.File，便于测试注入短写 / ENOSPC 等故障。
type walFile interface {
	io.Writer
	Sync() error
	Truncate(size int64) error
	Close() error
}

// SegmentWriter 向单个 WAL 段追加 record。不是并发安全的：
// 按设计（docs/lsm-design.md §5）由全局写锁串行使用。
type SegmentWriter struct {
	mu        sync.Mutex // 仅保护 Sync 与 Append 的交错；同一时刻只有一个写者
	f         walFile
	off       int64 // 当前写入偏移（含段头）；写失败回退截断时使用
	syncedOff int64 // 最近一次 Sync 成功的偏移；Sync 失败回退截断到此
	failed    bool  // 写失败后置位：writer 报废（段已回退截断、保持可重放）
	failErr   error // 导致 poisoned 的原始错误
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

// syncDir 落盘目录项，保证崩溃后段文件本身可见。
// 包级变量以便测试断言（TestCreateSegmentDirSync）。
var syncDir = func(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// writeSegmentHeader 写入 6B 段头。
func writeSegmentHeader(w io.Writer) error {
	var hdr [walHeaderSize]byte
	hdr[0], hdr[1], hdr[2], hdr[3] = walMagic0, walMagic1, walMagic2, walMagic3
	binary.LittleEndian.PutUint16(hdr[4:], walVersion)
	_, err := w.Write(hdr[:])
	return err
}

// CreateSegment 创建新段并持久化（段头 fsync + fsync(dir)）：
// 否则崩溃可能让段文件随目录项一起消失，已 ack 的写无从重放
// （不变量 4；崩溃窗口见 docs/lsm-design.md §4）。文件已存在则报错——段号永不复用。
func CreateSegment(dir string, num uint64) (*SegmentWriter, error) {
	path := filepath.Join(dir, SegmentFileName(num))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*SegmentWriter, error) {
		// 清理半成品文件，避免调用方重试时撞 O_EXCL 的 EEXIST。
		f.Close()
		os.Remove(path)
		return nil, err
	}
	if err := writeSegmentHeader(f); err != nil {
		return fail(err)
	}
	if err := f.Sync(); err != nil {
		return fail(err)
	}
	if err := syncDir(dir); err != nil {
		return fail(err)
	}
	return &SegmentWriter{f: f, off: walHeaderSize, syncedOff: walHeaderSize}, nil
}

// Append 追加一条 record（len + crc + payload）。payload 必须非空且 ≤ 64MiB。
//
// 写失败（如 ENOSPC 短写）时：回退截断到本次 Append 的起点使段保持可重放，
// 并将 writer 置为 failed——后续 Append 一律报错，调用方必须轮换新段
// （见 docs/lsm-design.md §3.3）。
func (w *SegmentWriter) Append(payload []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failed {
		return fmt.Errorf("%w: previous write failed: %v", ErrWALPoisoned, w.failErr)
	}
	if len(payload) == 0 || len(payload) > maxRecordSize {
		return fmt.Errorf("lsm: invalid record size %d", len(payload))
	}
	buf := make([]byte, recordHeaderLen+len(payload))
	binary.LittleEndian.PutUint32(buf[0:4], uint32(len(payload)))
	binary.LittleEndian.PutUint32(buf[4:8], crc32.Checksum(payload, castagnoli))
	copy(buf[recordHeaderLen:], payload)
	if err := writeFull(w.f, buf); err != nil {
		w.f.Truncate(w.off) // 尽力回退；失败则由重放侧的尾部截断规则兜底
		w.failed = true
		w.failErr = err
		return fmt.Errorf("lsm: wal append: %w", err)
	}
	w.off += int64(len(buf))
	return nil
}

// Poisoned 报告 writer 是否已因写失败报废（调用方据此轮换新段）。
func (w *SegmentWriter) Poisoned() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.failed
}

// writeFull 循环写直到 p 全部落盘或出错。
func writeFull(w io.Writer, p []byte) error {
	for len(p) > 0 {
		n, err := w.Write(p)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		p = p[n:]
	}
	return nil
}

// Sync 将已追加的内容落盘并 fsync。
//
// Sync 失败与 Append 失败同等处理（docs/lsm-design.md §3.3）：record 可能
// 已进 page cache，不回退则后续 Sync 会把"已报错"的 batch 顺带刷盘。
// 因此回退截断到最近一次 Sync 成功的偏移（丢弃本次所有未 ack record）
// 并 poison writer，调用方必须轮换新段。
// 边界：fsync 失败语义上"结果未知"（数据可能已部分落盘），回退为尽力而为。
func (w *SegmentWriter) Sync() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failed {
		return fmt.Errorf("%w: previous write failed: %v", ErrWALPoisoned, w.failErr)
	}
	if err := w.f.Sync(); err != nil {
		w.f.Truncate(w.syncedOff) // 尽力回退未落盘的 record
		w.f.Sync()                // 尽力让回退落盘；不掩盖原始错误
		w.failed = true
		w.failErr = err
		return fmt.Errorf("lsm: wal sync: %w", err)
	}
	w.syncedOff = w.off
	return nil
}

// Close 关闭段文件（不隐式 Sync；调用方自行保证）。poisoned 后仍可用。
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
//   - 尾部 torn write / 零填充尾部 / 尾部损坏 → 告警并截断到 GoodOffset，返回成功
//     （截断的正当性：已 ack 数据必在最后一次 fsync 之前的字节前缀内，
//     首个损坏点之后的任何数据都未被 ack）；
//   - 中间损坏（其后还有非零字节/足够字节）→ ErrWALCorrupt。
//
// repair 为 true 时才实际截断文件（需写权限）；否则只上报。
func ReplaySegment(path string, repair bool, fn func(payload []byte) error) (ReplayStats, error) {
	var st ReplayStats
	flag := os.O_RDONLY
	if repair {
		flag = os.O_RDWR
	}
	f, err := os.OpenFile(path, flag, 0)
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
		if length == 0 {
			// 崩溃常在尾部留下零填充块（未写落的 extent 读为 0）；
			// 全零区域永远解析不出合法 record（len=0 非法），截断不丢任何数据。
			zero, err := allZeroToEOF(f)
			if err != nil {
				return st, err
			}
			if zero {
				return truncateTail(f, path, off, size, repair, st)
			}
			// 零长度但其后还有非零字节：中间损坏。
			return st, fmt.Errorf("%w: %s: zero record length at offset %d with data following",
				ErrWALCorrupt, path, off)
		}
		if length > maxRecordSize {
			if off+recordHeaderLen+int64(length) > size {
				// record 声称的字节超出 EOF：尾部垃圾（torn/位翻转）。
				return truncateTail(f, path, off, size, repair, st)
			}
			// 其后还有足够字节：中间损坏。
			return st, fmt.Errorf("%w: %s: insane record length %d at offset %d",
				ErrWALCorrupt, path, length, off)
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
			// 兼容 preallocation 形态（坏 record 之后全零）：
			// 与 len==0 同理，全零区域无合法 record，截断不丢数据。
			zero, zerr := allZeroToEOF(f)
			if zerr != nil {
				return st, zerr
			}
			if zero {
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

// allZeroToEOF 报告从当前位置到 EOF 是否全为 0 字节。
func allZeroToEOF(f *os.File) (bool, error) {
	var buf [32 << 10]byte
	for {
		n, err := f.Read(buf[:])
		for _, b := range buf[:n] {
			if b != 0 {
				return false, nil
			}
		}
		if err == io.EOF {
			return true, nil
		}
		if err != nil {
			return false, err
		}
	}
}

// truncateTail 处理尾部损坏：截断（repair 时）并返回带 Truncated 标记的结果。
// off 为最后一条完好 record 的末尾偏移。截断后立即 fsync，
// 让"修好的段"立刻持久，避免下次重放又走一遍截断。
func truncateTail(
	f *os.File, path string, off, size int64, repair bool, st ReplayStats,
) (ReplayStats, error) {
	st.Truncated = true
	st.GoodOffset = off
	if off < size && repair {
		if err := f.Truncate(off); err != nil {
			return st, err
		}
		if err := f.Sync(); err != nil {
			return st, err
		}
	}
	return st, nil
}
