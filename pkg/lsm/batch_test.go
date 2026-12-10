package lsm

import (
	"bytes"
	"errors"
	"testing"
)

func TestBatchRoundtrip(t *testing.T) {
	var b Batch
	b.Put([]byte("a"), []byte("1"))
	b.Put([]byte("empty"), nil)                   // 空 value 合法
	b.Delete([]byte("d"))                         // tombstone
	b.Put([]byte{0x00, 0xff, 0x00}, []byte{0x00}) // 二进制 key

	enc, err := b.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	got, err := DecodeBatch(enc)
	if err != nil {
		t.Fatalf("DecodeBatch: %v", err)
	}
	if got.Len() != b.Len() {
		t.Fatalf("len %d != %d", got.Len(), b.Len())
	}
	for i, want := range b.Entries {
		e := got.Entries[i]
		if e.Op != want.Op || !bytes.Equal(e.Key, want.Key) || !bytes.Equal(e.Value, want.Value) {
			t.Fatalf("entry %d = %+v, want %+v", i, e, want)
		}
	}
}

func TestBatchEncodeEmpty(t *testing.T) {
	var b Batch
	if _, err := b.Encode(); !errors.Is(err, ErrBatchCorrupt) {
		t.Fatalf("expected ErrBatchCorrupt, got %v", err)
	}
}

func TestBatchEncodeInvalid(t *testing.T) {
	cases := map[string]Batch{
		"bad op":            {Entries: []Entry{{Op: 9, Key: []byte("k")}}},
		"empty key":         {Entries: []Entry{{Op: OpPut, Key: nil}}},
		"delete with value": {Entries: []Entry{{Op: OpDelete, Key: []byte("k"), Value: []byte("v")}}},
	}
	for name, b := range cases {
		if _, err := b.Encode(); !errors.Is(err, ErrBatchCorrupt) {
			t.Fatalf("%s: expected ErrBatchCorrupt, got %v", name, err)
		}
	}
}

func TestBatchDecodeCorrupt(t *testing.T) {
	valid := func() []byte {
		var b Batch
		b.Put([]byte("k"), []byte("v"))
		b.Delete([]byte("d"))
		enc, err := b.Encode()
		if err != nil {
			t.Fatal(err)
		}
		return enc
	}
	// 在合法编码上改 klen/vlen 字段的偏移：count(4) + op(1)。
	const klenOff = 5

	cases := map[string][]byte{
		"short count":      valid()[:2],
		"zero count":       {0, 0, 0, 0},
		"trailing garbage": append(valid(), 0x00),
		"truncated entry":  valid()[:len(valid())-1],
		// count=1, op=3（非法）, klen=1, key='k', vlen=0
		"bad op": {1, 0, 0, 0, 3, 1, 0, 0, 0, 'k', 0, 0, 0, 0},
		// count=1, op=Put, klen=0（非法）, vlen=0
		"zero klen": {1, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0},
		// count=1, op=Delete, klen=1, key='k', vlen=1, value='v'（Delete 带 value，非法）
		"delete with value": {1, 0, 0, 0, 2, 1, 0, 0, 0, 'k', 1, 0, 0, 0, 'v'},
		// klen = 0xffffffff（越界）
		"klen overflow": func() []byte {
			p := valid()
			p[klenOff], p[klenOff+1], p[klenOff+2], p[klenOff+3] = 0xff, 0xff, 0xff, 0xff
			return p
		}(),
		// vlen = 0xffffffff（越界）：count=1, op=Put, klen=1, key='k'
		"vlen overflow": {1, 0, 0, 0, 1, 1, 0, 0, 0, 'k', 0xff, 0xff, 0xff, 0xff},
	}
	for name, p := range cases {
		if _, err := DecodeBatch(p); !errors.Is(err, ErrBatchCorrupt) {
			t.Fatalf("%s: expected ErrBatchCorrupt, got %v", name, err)
		}
	}
}
