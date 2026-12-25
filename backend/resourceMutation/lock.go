package resourceMutation

// 共享可取消的资源变更互斥（联合治理方案 §3.2）：作品/文件等资源变更身份的进程内
// 键互斥基础，由 app.go 装配为进程内单例，同进程的业务入口共用同一实例。
//
// 纪律（计划 §3.2.4/§3.2.5，database.md 事务连接约束）：
//   - 同键串行、异键并行；多键申请全或无，键集内部去重并按稳定字典序排序后申请
//     （调用方无须自行排序，交叉申请无死锁）。
//   - 等待可经 context 取消，取消立即移除等待者并回收空键条目；授予与释放同临界区
//     完成——释放只会把键交到确实可授予的等待者手里，不会被其他线程误认作空闲旁路
//     排队的等待者（无丢失唤醒、无插队）。
//   - 键引用计数回收：无人持有且无人等待的键条目即时移除。
//   - 锁不可重入：上层已持有的锁范围经显式传递复用（调用方把锁凭据传给下层或先释放），
//     同一执行流对同键重复申请会自我等待。锁等待期间绝不持有 SQLite 写连接
//     （本服务纯内存，永不触库；调用方须在事务外申请锁）。
//   - 跨重启的所有权不由本服务承载：进程内互斥之外的操作归属与幂等判定由持久化
//     操作记录体现（backup 恢复账本既有 WithOperation/Claim 能力，业务恢复记录归
//     resourceMutation journal，阶段3 落地）。

import (
	"context"
	"errors"
	"sort"
	"sync"

	"github.com/library-squirrel/backend/base/model/entity"
)

// ErrNoKeys 申请键集为空（全部键为空串或未传键）
var ErrNoKeys = errors.New("资源互斥申请键集为空")

// Mutex 键互斥服务（进程内单例，app.go 装配共享）。零值不可用，经 NewMutex 构造。
type Mutex struct {
	mu      sync.Mutex
	entries map[string]*mutexKeyEntry // 键 → 持有计数与等待登记
	queue   []*mutexWaiter            // 全局等待队列（登记序；授予扫描按登记序优先）
	// releaseObserver 释放观察者（阶段4 提交窗槽位协调装配注入；可选）。每次 Release
	// 在本服务临界区内以规范化键集回调——回调方不得调用本互斥的任何方法（同锁重入死锁），
	// 只允许读自身登记表并做非阻塞唤醒投递。nil=无观察者
	releaseObserver func(keys []string)
}

// mutexKeyEntry 单键状态：holders>0 即被持有；waiters 非空即有排队者。
// holders==0 且 waiters 非空的条目是对排队者的「预留」——新申请不得把该键当作空闲
// 旁路插队，只能排队（先到先得的公平语义）。
type mutexKeyEntry struct {
	holders int
	waiters []*mutexWaiter
}

// mutexWaiter 一个等待中的多键申请（keys 为规范化后的键集）
type mutexWaiter struct {
	keys    []string
	ready   chan struct{} // 授予信号（授予与取消均在服务临界区内定夺，无竞态窗口）
	granted bool
}

// NewMutex 创建键互斥服务
func NewMutex() *Mutex {
	return &Mutex{entries: make(map[string]*mutexKeyEntry)}
}

// SetReleaseObserver 注入释放观察者（app.go 装配调用）：全部凭据释放（含取消收口释放）
// 都以规范化键集回调一次。回调契约见 Mutex.releaseObserver 注释
func (m *Mutex) SetReleaseObserver(observer func(keys []string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.releaseObserver = observer
}

// Acquire 取得全部键的互斥（全或无）：全部键空闲即持有；否则登记排队等待，
// 等待可经 ctx 取消（取消立即移除等待者并返回 ctx.Err()）。键集内部去重并按
// 稳定字典序排序——多键申请的顺序由本服务固定，交叉申请无死锁。
// 返回的 Guard 必须由调用方 Release（幂等）；锁不可重入。
func (m *Mutex) Acquire(ctx context.Context, keys ...string) (*Guard, error) {
	norm := NormalizeKeys(keys)
	if len(norm) == 0 {
		return nil, ErrNoKeys
	}
	m.mu.Lock()
	if m.allFreeLocked(norm) {
		m.holdLocked(norm)
		m.mu.Unlock()
		return &Guard{m: m, keys: norm}, nil
	}
	w := &mutexWaiter{keys: norm, ready: make(chan struct{})}
	m.enqueueLocked(w)
	m.mu.Unlock()

	select {
	case <-w.ready:
		return &Guard{m: m, keys: norm}, nil
	case <-ctx.Done():
		m.mu.Lock()
		if w.granted {
			// 授予与取消同时就绪：授予已在本服务临界区生效，按持有收口后立即释放，
			// 不泄漏锁、不让后续等待者空等
			m.mu.Unlock()
			g := &Guard{m: m, keys: norm}
			g.Release()
			return nil, ctx.Err()
		}
		m.removeWaiterLocked(w)
		m.mu.Unlock()
		return nil, ctx.Err()
	}
}

// TryAcquire 非阻塞尝试取得全部键；任一键不可得立即返回 false，不排队不等待。
// 供上层调度面（执行槽位重取后的非阻塞锁尝试）使用
func (m *Mutex) TryAcquire(keys ...string) (*Guard, bool) {
	norm := NormalizeKeys(keys)
	if len(norm) == 0 {
		return nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.allFreeLocked(norm) {
		return nil, false
	}
	m.holdLocked(norm)
	return &Guard{m: m, keys: norm}, true
}

// Guard 一把（多键）互斥持有凭据。Release 幂等；凭据不可跨 goroutine 复制使用
// （持有与释放应同执行流，锁不可重入的纪律见包注释）
type Guard struct {
	m        *Mutex
	keys     []string
	released bool // 仅在 m.mu 临界区内读写
}

// Keys 返回本凭据持有的规范化键集（去重、稳定字典序；快照拷贝）
func (g *Guard) Keys() []string {
	if g == nil {
		return nil
	}
	g.m.mu.Lock()
	defer g.m.mu.Unlock()
	out := make([]string, len(g.keys))
	copy(out, g.keys)
	return out
}

// Release 释放全部键并唤醒可授予的等待者（幂等，重复调用无副作用）。
// 授予在本临界区内完成：被唤醒等待者的持锁计数先于本调用返回生效，
// 其间任何新申请都看不到「空闲」窗口
func (g *Guard) Release() {
	if g == nil {
		return
	}
	g.m.mu.Lock()
	defer g.m.mu.Unlock()
	if g.released {
		return
	}
	g.released = true
	for _, k := range g.keys {
		e, ok := g.m.entries[k]
		if !ok {
			continue
		}
		if e.holders > 0 {
			e.holders--
		}
		if e.holders == 0 && len(e.waiters) == 0 {
			delete(g.m.entries, k) // 键引用回收：无人持有且无人等待
		}
	}
	g.m.grantEligibleLocked()
	if g.m.releaseObserver != nil {
		// 释放事件外发（仍在临界区内）：观察者据此唤醒提交窗等待者（阶段4 决策6——
		// 锁状态变更以事件驱动通知，不经观察者则等待者无释放可感知）
		keys := make([]string, len(g.keys))
		copy(keys, g.keys)
		g.m.releaseObserver(keys)
	}
}

// NormalizeKeys 申请键集规范化：过滤空键、去重、稳定字典序排序。
// 键的语义规范化（分隔符/大小写折叠）由键构造助手（FileLockKey/WorkLockKey）承载，
// 本函数不做语义折叠
func NormalizeKeys(keys []string) []string {
	seen := make(map[string]struct{}, len(keys))
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		if k == "" {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// FileLockKey 文件锁键（阶段1设计手记 §2）：库根键 + relPath 键复合。输入 relPath 为
// workDir 相对路径（两域纪律：relPath 域，分隔符/大小写折叠复用 backup 既有规范化口径
// NormalizeBackupRelPathKey，Windows 大小写不敏感语义对齐）——库根不同的同名相对路径
// 不互斥，同一库根的书写形态变体收敛到同一把锁
func FileLockKey(workDir, relPath string) string {
	return "file\x00" + entity.NormalizeBackupWorkdirKey(workDir) + "\x00" + entity.NormalizeBackupRelPathKey(relPath)
}

// WorkLockKey 作品锁键（阶段1设计手记 §1-§2）：站点复合键 (site_key, site_work_id)。
// 复合键来自数据库作品身份（恒定原文，不做大小写折叠）；活作品行 ID 双确认由调用方
// 在持锁后核验（锁身份解析到行，见阶段1手记 §2.1），本键只承载复合键维度
func WorkLockKey(siteKey, siteWorkID string) string {
	return "work\x00" + siteKey + "\x00" + siteWorkID
}

// enqueueLocked 登记等待者：写入全部键条目的等待登记与全局队列（持有 m.mu）
func (m *Mutex) enqueueLocked(w *mutexWaiter) {
	for _, k := range w.keys {
		e := m.entryLocked(k)
		e.waiters = append(e.waiters, w)
	}
	m.queue = append(m.queue, w)
}

// entryLocked 取（或建）键条目（持有 m.mu）
func (m *Mutex) entryLocked(key string) *mutexKeyEntry {
	e, ok := m.entries[key]
	if !ok {
		e = &mutexKeyEntry{}
		m.entries[key] = e
	}
	return e
}

// allFreeLocked 新申请的空闲判定：条目不存在，或 holders==0 且无排队者。
// 有排队者未授予的键视作「预留」——新申请不得旁路插队，只能排队（持有 m.mu）
func (m *Mutex) allFreeLocked(keys []string) bool {
	for _, k := range keys {
		e, ok := m.entries[k]
		if !ok {
			continue
		}
		if e.holders > 0 || len(e.waiters) > 0 {
			return false
		}
	}
	return true
}

// freeForLocked 候选等待者的可授予判定：全部键均无持有者即可授予。
// 排队登记不阻塞授予——授予扫描按全局登记序逐一评估，登记序早的候选先获评估；
// 不可授予者（部分键仍被持有）被跳过，不阻塞其后只需空闲键的候选（first-fit 授予）
// （持有 m.mu）
func (m *Mutex) freeForLocked(keys []string) bool {
	for _, k := range keys {
		if e, ok := m.entries[k]; ok && e.holders > 0 {
			return false
		}
	}
	return true
}

// holdLocked 对全部键计入持有（持有 m.mu）
func (m *Mutex) holdLocked(keys []string) {
	for _, k := range keys {
		m.entryLocked(k).holders++
	}
}

// removeWaiterLocked 从键条目等待登记与全局队列摘除等待者，并回收因此变空的键条目
// （取消等待立即移除等待者；引用计数回收）（持有 m.mu）
func (m *Mutex) removeWaiterLocked(w *mutexWaiter) {
	for _, k := range w.keys {
		e, ok := m.entries[k]
		if !ok {
			continue
		}
		for i, cand := range e.waiters {
			if cand == w {
				e.waiters = append(e.waiters[:i], e.waiters[i+1:]...)
				break
			}
		}
		if e.holders == 0 && len(e.waiters) == 0 {
			delete(m.entries, k)
		}
	}
	for i, cand := range m.queue {
		if cand == w {
			m.queue = append(m.queue[:i], m.queue[i+1:]...)
			break
		}
	}
}

// grantEligibleLocked 释放/登记后的授予扫描：按登记序把全部键集空闲的等待者逐一授予
// （持有 m.mu）。被授予者即刻计入持有并出队——其后候选若需要这些键，本轮不再可授予；
// 全或无授予保证多键申请要么整体得到、要么整体排队，无死锁
func (m *Mutex) grantEligibleLocked() {
	for i := 0; i < len(m.queue); {
		w := m.queue[i]
		if !m.freeForLocked(w.keys) {
			i++
			continue
		}
		m.holdLocked(w.keys)
		w.granted = true
		for _, k := range w.keys {
			e := m.entries[k]
			for j, cand := range e.waiters {
				if cand == w {
					e.waiters = append(e.waiters[:j], e.waiters[j+1:]...)
					break
				}
			}
		}
		m.queue = append(m.queue[:i], m.queue[i+1:]...)
		close(w.ready)
		// 授予者已占键，同下标继续扫描（队列已缩短一位）
	}
}
