// SQL 分类结果缓存（方案 3.2「完整 SQL 模板缓存」，阶段2）：进程内有界 LRU。
// 键 = GORM 完成参数位置展开后的实际 SQL 文本（绑定参数与语句文本分离，同模板
// 不同绑定值共享分类；不同长度 IN、不同条件结构或实际内嵌文字分别分类——决策5），
// 值 = 分类结果 + 写入时的数据库结构代次。数据表内容与查询结果不进入缓存。
//
// 契约（阶段2 验收）：命中 / 首次未命中 / 同键合并等待（在 sql_classifier.go 的
// 编译作业层，本结构不感知等待）/ 淘汰（LRU 最近使用）/ 超限不缓存（单条键超出
// 字节预算时当次分类执行但不入缓存）/ 容量与字节量统计（含完整文本字节，索引
// 结构开销按条数另计估算）。缓存锁仅保护查询、更新和最近使用顺序，不做任何
// SQLite 编译或连接等待。

package database

import (
	"container/list"
	"sync"
)

// sqlClassIndexOverheadPerEntry 单条目索引结构开销估算（字节）：map 槽位 + list
// 元素 + 条目结构（key 头/两整型/对齐）。仅用于容量报告的「另计」项，非精确值
const sqlClassIndexOverheadPerEntry = 160

// sqlClassEntry 缓存条目：键文本 + 分类结果 + 写入时代次。旧代次条目在新代次读取
// 时视为未命中并即时清除，在途旧代次结果不写入新代次（方案 3.2 代次隔离）
type sqlClassEntry struct {
	key   string
	kind  SQLKind
	epoch uint64
}

// sqlClassCache 并发安全的有界 LRU：按最近使用时间淘汰，限制记录数与键文本总
// 字节量。同键覆盖写入不改变字节量；淘汰自最近最少使用端进行
type sqlClassCache struct {
	mu          sync.Mutex
	maxEntries  int
	maxKeyBytes int64
	entries     map[string]*list.Element
	order       *list.List // front = 最近使用
	keyBytes    int64

	hits       int64 // 命中
	misses     int64 // 未命中（含命中时代次不符的清除重查）
	evictions  int64 // LRU 淘汰
	overLimit  int64 // 超限不缓存（单条键超出字节预算）
	staleDrops int64 // 旧代次条目清除
}

func newSQLClassCache(maxEntries int, maxKeyBytes int64) *sqlClassCache {
	return &sqlClassCache{
		maxEntries:  maxEntries,
		maxKeyBytes: maxKeyBytes,
		entries:     make(map[string]*list.Element, maxEntries),
		order:       list.New(),
	}
}

// get 按（键, 代次）查询：命中返回分类结果并前移至最近使用；代次不符的残留条目
// 即时清除并按未命中计
func (c *sqlClassCache) get(key string, epoch uint64) (SQLKind, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.entries[key]
	if !ok {
		c.misses++
		return 0, false
	}
	entry := el.Value.(*sqlClassEntry)
	if entry.epoch != epoch {
		c.removeElement(el)
		c.staleDrops++
		c.misses++
		return 0, false
	}
	c.order.MoveToFront(el)
	c.hits++
	return entry.kind, true
}

// store 按（键, 代次）写入：单条键超出字节预算时计数超限不入缓存（当次分类由
// 调用方照常使用）；同键同代次覆盖前移；同键旧代次残留先清除再写入
func (c *sqlClassCache) store(key string, epoch uint64, kind SQLKind) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if int64(len(key)) > c.maxKeyBytes {
		c.overLimit++
		return
	}
	if el, ok := c.entries[key]; ok {
		entry := el.Value.(*sqlClassEntry)
		if entry.epoch == epoch {
			entry.kind = kind
			c.order.MoveToFront(el)
			return
		}
		c.removeElement(el)
		c.staleDrops++
	}
	c.entries[key] = c.order.PushFront(&sqlClassEntry{key: key, kind: kind, epoch: epoch})
	c.keyBytes += int64(len(key))
	for c.order.Len() > c.maxEntries || c.keyBytes > c.maxKeyBytes {
		back := c.order.Back()
		if back == nil {
			break
		}
		c.removeElement(back)
		c.evictions++
	}
}

// reset 清空全部条目（结构代次失效时由分类器调用）
func (c *sqlClassCache) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = make(map[string]*list.Element, c.maxEntries)
	c.order.Init()
	c.keyBytes = 0
}

func (c *sqlClassCache) removeElement(el *list.Element) {
	entry := el.Value.(*sqlClassEntry)
	delete(c.entries, entry.key)
	c.keyBytes -= int64(len(entry.key))
	c.order.Remove(el)
}

// SQLClassCacheStats 缓存统计快照：容量含完整键文本字节，索引结构开销按条数另计
// 估算（ApproxIndexBytes，非精确值）
type SQLClassCacheStats struct {
	Entries          int   // 当前条数
	KeyBytes         int64 // 当前键文本总字节
	ApproxIndexBytes int64 // 索引结构开销估算（条数×单条目估算）
	MaxEntries       int   // 容量上限（条）
	MaxKeyBytes      int64 // 容量上限（键文本字节）

	Hits       int64
	Misses     int64
	Evictions  int64
	OverLimit  int64
	StaleDrops int64
}

func (c *sqlClassCache) stats() SQLClassCacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	return SQLClassCacheStats{
		Entries:          len(c.entries),
		KeyBytes:         c.keyBytes,
		ApproxIndexBytes: int64(len(c.entries)) * sqlClassIndexOverheadPerEntry,
		MaxEntries:       c.maxEntries,
		MaxKeyBytes:      c.maxKeyBytes,
		Hits:             c.hits,
		Misses:           c.misses,
		Evictions:        c.evictions,
		OverLimit:        c.overLimit,
		StaleDrops:       c.staleDrops,
	}
}
