package lsm

import (
	"math/rand"
	"sync/atomic"
	"time"
)

// skiplist 是 LevelDB 式无锁跳表（docs/lsm-design.md §5）：
// 全局写锁保证单写者，读路径无锁。节点自底向上逐层 atomic 发布——
// 上层链接建立前下层已完整，读者沿 next 遍历不会看到半成品节点。
type skiplist struct {
	head   *skiplistNode
	cmp    func(a, b []byte) int
	rand   *rand.Rand // 仅写者使用
	height atomic.Int32
}

const (
	skiplistMaxHeight = 12
	skiplistP         = 4 // 1/4 概率升层
)

type skiplistNode struct {
	key   []byte
	value atomic.Pointer[skiplistValue]
	next  [skiplistMaxHeight]atomic.Pointer[skiplistNode]
}

// skiplistValue 是节点的可原子替换值（同 key 覆盖时整体换指针）。
type skiplistValue struct {
	op    Op
	value []byte
}

func newSkiplist(cmp func(a, b []byte) int) *skiplist {
	s := &skiplist{
		head: &skiplistNode{},
		cmp:  cmp,
		// 时间种子：让各 memtable 实例的层高序列不同（层高与 key 无关，
		// 固定种子本就无安全含义，仅让 -race 测试覆盖更多形状）。
		rand: rand.New(rand.NewSource(time.Now().UnixNano())),
	}
	s.height.Store(1)
	return s
}

// insert 插入或覆盖 key。返回被覆盖的旧值（没有时 replaced=false）。
// 仅写者可调用（全局写锁保证）。
// key（仅新节点）与 value 会被拷贝进跳表，调用方无需预先拷贝。
func (s *skiplist) insert(key []byte, v skiplistValue) (old skiplistValue, replaced bool) {
	v.value = append([]byte(nil), v.value...)
	var prev [skiplistMaxHeight]*skiplistNode
	cur, found := s.findSplice(key, &prev)
	if found {
		old = *cur.value.Load()
		cur.value.Store(&v)
		return old, true
	}
	h := s.randomHeight()
	if ph := int(s.height.Load()); h > ph {
		for i := ph; i < h; i++ {
			prev[i] = s.head
		}
		s.height.Store(int32(h))
	}
	n := &skiplistNode{key: append([]byte(nil), key...)}
	n.value.Store(&v)
	// 自底向上发布：level 0 先链接。
	for i := 0; i < h; i++ {
		n.next[i].Store(prev[i].next[i].Load())
		prev[i].next[i].Store(n)
	}
	return skiplistValue{}, false
}

// findSplice 定位 key 在各层的前驱；若 level 0 存在等值节点则返回之。
func (s *skiplist) findSplice(key []byte, prev *[skiplistMaxHeight]*skiplistNode) (*skiplistNode, bool) {
	p := s.head
	for lvl := int(s.height.Load()) - 1; lvl >= 0; lvl-- {
		for {
			n := p.next[lvl].Load()
			if n == nil || s.cmp(n.key, key) >= 0 {
				break
			}
			p = n
		}
		prev[lvl] = p
	}
	cur := prev[0].next[0].Load()
	if cur != nil && s.cmp(cur.key, key) == 0 {
		return cur, true
	}
	return nil, false
}

// findGE 返回第一个 key >= 给定 key 的节点（无则 nil）。读路径，无锁。
func (s *skiplist) findGE(key []byte) *skiplistNode {
	p := s.head
	for lvl := int(s.height.Load()) - 1; lvl >= 0; lvl-- {
		for {
			n := p.next[lvl].Load()
			if n == nil {
				break
			}
			if s.cmp(n.key, key) < 0 {
				p = n
				continue
			}
			if lvl == 0 {
				return n
			}
			break
		}
	}
	return nil
}

func (s *skiplist) randomHeight() int {
	h := 1
	for h < skiplistMaxHeight && s.rand.Intn(skiplistP) == 0 {
		h++
	}
	return h
}
