package lsm

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// Batch 序列化格式见 docs/lsm-design.md §3.2：
//
//	count(u32 LE)   entry 数，必须 ≥ 1
//	entry × count：
//	  op(1B)        1 = Put、2 = Delete；其余取值保留
//	  klen(u32 LE)  key 长度（≥ 1）
//	  key(klen B)
//	  vlen(u32 LE)  value 长度（Put 可为 0；Delete 必须为 0——tombstone 由 op 标识）
//	  value(vlen B)
//
// 一个 Batch 序列化为一条 WAL record（原子性来源）。

// Op 是 batch entry 的操作类型。
type Op uint8

const (
	OpPut    Op = 1
	OpDelete Op = 2
)

// ErrBatchCorrupt 表示 batch 编解码校验失败
// （crc 兜磁盘损坏，此错误兜序列化 bug / 逻辑损坏）。
var ErrBatchCorrupt = errors.New("lsm: batch corrupt")

// Entry 是 batch 中的一条写操作。
type Entry struct {
	Op    Op
	Key   []byte
	Value []byte // OpDelete 时必须为空
}

// Batch 是一组原子写入的操作集合。
type Batch struct {
	Entries []Entry
}

// Put 追加一条 Put 操作。
func (b *Batch) Put(key, value []byte) {
	b.Entries = append(b.Entries, Entry{Op: OpPut, Key: key, Value: value})
}

// Delete 追加一条 Delete 操作（tombstone）。
func (b *Batch) Delete(key []byte) {
	b.Entries = append(b.Entries, Entry{Op: OpDelete, Key: key})
}

// Len 返回 entry 数。
func (b *Batch) Len() int { return len(b.Entries) }

// Encode 序列化 batch。entry 数为 0 时报错（对齐 §3.2 count ≥ 1，
// 且 WAL Append 本来就拒空 payload）。
func (b *Batch) Encode() ([]byte, error) {
	if len(b.Entries) == 0 {
		return nil, fmt.Errorf("%w: empty batch", ErrBatchCorrupt)
	}
	n := 4
	for i, e := range b.Entries {
		if err := validateEntry(e); err != nil {
			return nil, fmt.Errorf("%w: entry %d: %v", ErrBatchCorrupt, i, err)
		}
		n += 1 + 4 + len(e.Key) + 4 + len(e.Value)
	}
	buf := make([]byte, n)
	binary.LittleEndian.PutUint32(buf, uint32(len(b.Entries)))
	off := 4
	for _, e := range b.Entries {
		buf[off] = byte(e.Op)
		off++
		binary.LittleEndian.PutUint32(buf[off:], uint32(len(e.Key)))
		off += 4
		copy(buf[off:], e.Key)
		off += len(e.Key)
		binary.LittleEndian.PutUint32(buf[off:], uint32(len(e.Value)))
		off += 4
		copy(buf[off:], e.Value)
		off += len(e.Value)
	}
	return buf, nil
}

// DecodeBatch 反序列化 batch。严格校验（§3.2）：解析后消费字节数
// 必须恰好等于 payload 长度。返回的 Entry 与 p 共享底层内存
// （WAL 重放场景每条 record 都是新分配的 buffer，调用方如需长期持有须拷贝）。
func DecodeBatch(p []byte) (Batch, error) {
	var b Batch
	if len(p) < 4 {
		return b, fmt.Errorf("%w: short count", ErrBatchCorrupt)
	}
	count := binary.LittleEndian.Uint32(p)
	if count == 0 {
		return b, fmt.Errorf("%w: zero count", ErrBatchCorrupt)
	}
	off := 4
	for i := uint32(0); i < count; i++ {
		if len(p)-off < 1+4+4 { // op + klen + vlen
			return b, fmt.Errorf("%w: short header of entry %d", ErrBatchCorrupt, i)
		}
		e := Entry{Op: Op(p[off])}
		off++
		klen := binary.LittleEndian.Uint32(p[off:])
		off += 4
		if uint64(klen) > uint64(len(p)-off-4) { // 至少还要留 vlen 的 4B
			return b, fmt.Errorf("%w: key of entry %d overflows", ErrBatchCorrupt, i)
		}
		e.Key = p[off : off+int(klen)]
		off += int(klen)
		vlen := binary.LittleEndian.Uint32(p[off:])
		off += 4
		if uint64(vlen) > uint64(len(p)-off) {
			return b, fmt.Errorf("%w: value of entry %d overflows", ErrBatchCorrupt, i)
		}
		e.Value = p[off : off+int(vlen)]
		off += int(vlen)
		if err := validateEntry(e); err != nil {
			return b, fmt.Errorf("%w: entry %d: %v", ErrBatchCorrupt, i, err)
		}
		b.Entries = append(b.Entries, e)
	}
	if off != len(p) {
		return b, fmt.Errorf("%w: %d trailing bytes", ErrBatchCorrupt, len(p)-off)
	}
	return b, nil
}

func validateEntry(e Entry) error {
	if e.Op != OpPut && e.Op != OpDelete {
		return fmt.Errorf("unknown op %d", e.Op)
	}
	if len(e.Key) == 0 {
		return errors.New("empty key")
	}
	if e.Op == OpDelete && len(e.Value) != 0 {
		return errors.New("delete entry with value")
	}
	return nil
}
