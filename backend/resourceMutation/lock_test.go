package resourceMutation

// 共享可取消互斥的行为测试（阶段2 退出标准）：同键串行、异键并行、取消等待立即移除
// 等待者、锁引用回收、多键固定排序无死锁、释放即移交不插队。

import (
	"context"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// mustAcquire 测试助手：限时取得锁，失败即 Fatal（防用例自身死锁挂死测试进程）
func mustAcquire(t *testing.T, m *Mutex, timeout time.Duration, keys ...string) *Guard {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	g, err := m.Acquire(ctx, keys...)
	if err != nil {
		t.Fatalf("取得锁 %v 失败: %v", keys, err)
	}
	return g
}

// TestMutexSameKeySerializes 同键串行：N 路并发申请同一键，任意时刻至多一路在
// 临界区内；全部依次完成后无残留条目
func TestMutexSameKeySerializes(t *testing.T) {
	m := NewMutex()
	const goroutines = 8
	var inSection int
	var overlap int
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			g, err := m.Acquire(context.Background(), "k")
			if err != nil {
				t.Errorf("同键申请失败: %v", err)
				return
			}
			inSection++
			if inSection > 1 {
				overlap++
			}
			inSection--
			g.Release()
		}()
	}
	wg.Wait()
	if overlap != 0 {
		t.Fatalf("同键出现 %d 次并发持有（互斥破坏）", overlap)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.entries) != 0 {
		t.Fatalf("全部释放后应无残留键条目，实际 %d 个", len(m.entries))
	}
}

// TestMutexDifferentKeysParallel 异键并行：两把不同键的锁可以同时被持有——双方各自
// 取得互异键后在临界区内会合，任一方先到即已证明并行授予成立；若误串行化，
// 一方持锁会阻塞另一方申请，会合不成立（10s 护栏裁决）
func TestMutexDifferentKeysParallel(t *testing.T) {
	m := NewMutex()
	metA := make(chan struct{})
	metB := make(chan struct{})
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		g := mustAcquire(t, m, time.Second, "a")
		close(metA)
		<-metB // 等 b 方也进入临界区——异键并行下双方可同时持有
		g.Release()
	}()
	go func() {
		defer wg.Done()
		g := mustAcquire(t, m, time.Second, "b")
		<-metA
		close(metB)
		g.Release()
	}()
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("异键申请未并行授予（疑似串行化或死锁）")
	}
}

// TestMutexAcquireCancelRemovesWaiter 取消等待立即移除等待者：取消后不残留排队记录、
// 不残留键条目（预留解除）；此后同键申请立即成功（无幽灵等待者占用）
func TestMutexAcquireCancelRemovesWaiter(t *testing.T) {
	m := NewMutex()
	holder := mustAcquire(t, m, time.Second, "k")

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := m.Acquire(ctx, "k")
		errCh <- err
	}()
	// 确认等待者已登记再取消
	deadline := time.Now().Add(2 * time.Second)
	for {
		m.mu.Lock()
		waiting := len(m.queue)
		m.mu.Unlock()
		if waiting == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("等待者未按预期登记排队")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("取消后的等待应返回错误而非授予")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("取消等待未及时返回（等待者未立即移除）")
	}
	m.mu.Lock()
	queued := len(m.queue)
	kEntry, hasEntry := m.entries["k"]
	kWaiters := 0
	if hasEntry {
		kWaiters = len(kEntry.waiters)
	}
	m.mu.Unlock()
	if queued != 0 || kWaiters != 0 {
		t.Fatalf("取消后等待登记应立即移除（queue=%d kWaiters=%d）", queued, kWaiters)
	}
	// 持有者释放后同键申请立即成功——锁未被幽灵等待者误占；随后键条目随释放回收
	holder.Release()
	g := mustAcquire(t, m, time.Second, "k")
	g.Release()
	m.mu.Lock()
	left := len(m.entries)
	m.mu.Unlock()
	if left != 0 {
		t.Fatalf("全部释放后应无残留条目，实际 %d 个", left)
	}
}

// TestMutexReleaseHandsOffToWaiter 释放即移交：排队中的等待者在持锁者释放的同一临界区
// 内被授予——释放返回后新申请不得把键误认作空闲插队（无丢失唤醒、无旁路）
func TestMutexReleaseHandsOffToWaiter(t *testing.T) {
	m := NewMutex()
	holder := mustAcquire(t, m, time.Second, "k")

	granted := make(chan *Guard, 1)
	go func() {
		g, err := m.Acquire(context.Background(), "k")
		if err != nil {
			t.Errorf("排队申请失败: %v", err)
			return
		}
		granted <- g
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		m.mu.Lock()
		waiting := len(m.queue)
		m.mu.Unlock()
		if waiting == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("等待者未按预期登记排队")
		}
		time.Sleep(time.Millisecond)
	}
	holder.Release()
	var waiter *Guard
	select {
	case waiter = <-granted:
	case <-time.After(2 * time.Second):
		t.Fatal("释放未唤醒排队的等待者（丢失唤醒）")
	}
	// 等待者已持有：TryAcquire 必须失败（不插队）
	if g, ok := m.TryAcquire("k"); ok {
		g.Release()
		t.Fatal("移交后新申请不得视为空闲（插队）")
	}
	waiter.Release()
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.entries) != 0 {
		t.Fatalf("移交链结束后应无残留条目，实际 %d 个", len(m.entries))
	}
}

// TestMutexMultiKeyAllOrNothing 多键全或无与登记序预留：等待 {a,b} 整体时，
// 空闲的 a 不得被单键申请旁路取得（排队预留）；b 释放后等待者整体获得两键
func TestMutexMultiKeyAllOrNothing(t *testing.T) {
	m := NewMutex()
	gB := mustAcquire(t, m, time.Second, "b")

	granted := make(chan *Guard, 1)
	go func() {
		g, err := m.Acquire(context.Background(), "a", "b")
		if err != nil {
			t.Errorf("多键申请失败: %v", err)
			return
		}
		granted <- g
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		m.mu.Lock()
		waiting := len(m.queue)
		m.mu.Unlock()
		if waiting == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("多键等待者未按预期登记排队")
		}
		time.Sleep(time.Millisecond)
	}
	// a 空闲但被 {a,b} 等待者预留：单键申请 a 必须排队而非立即授予
	if g, ok := m.TryAcquire("a"); ok {
		g.Release()
		t.Fatal("被多键等待者预留的键不得旁路授予（插队）")
	}
	gB.Release()
	var guard *Guard
	select {
	case guard = <-granted:
	case <-time.After(2 * time.Second):
		t.Fatal("多键等待者未在全部键空闲后整体授予")
	}
	keys := guard.Keys()
	if len(keys) != 2 || keys[0] != "a" || keys[1] != "b" {
		t.Fatalf("授予键集应为排序去重的 [a b]，实际 %v", keys)
	}
	guard.Release()
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.entries) != 0 {
		t.Fatalf("结束后应无残留条目，实际 %d 个", len(m.entries))
	}
}

// TestMutexMultiKeyNoDeadlock 多键固定排序无死锁：多路并发以任意书写顺序申请
// 交叠键集（服务内部排序去重、全或无授予），全部完成；交叠键集的互斥由
// TestMutexSameKeySerializes 承载，本用例只裁决收口性
func TestMutexMultiKeyNoDeadlock(t *testing.T) {
	m := NewMutex()
	allKeys := []string{"a", "b", "c", "d", "e"}
	var wg sync.WaitGroup
	done := make(chan struct{})
	for i := 0; i < 24; i++ {
		wg.Add(1)
		go func(seed int) {
			defer wg.Done()
			// 每路取 2-3 个键，书写顺序按 seed 旋转（与规范化排序相反的形态）
			pick := append(append([]string{}, allKeys[seed%len(allKeys):]...), allKeys[:seed%3+1]...)
			g, err := m.Acquire(context.Background(), pick...)
			if err != nil {
				t.Errorf("多键申请 %v 失败: %v", pick, err)
				return
			}
			g.Release()
		}(i)
	}
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("多键交叠申请 10s 未收口（疑似死锁）")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.entries) != 0 {
		t.Fatalf("结束后应无残留条目，实际 %d 个", len(m.entries))
	}
}

// TestMutexDuplicateAndEmptyKeys 键集去重与空键过滤：重复键只计一次持锁（释放对称）；
// 全空键集报 ErrNoKeys
func TestMutexDuplicateAndEmptyKeys(t *testing.T) {
	m := NewMutex()
	g := mustAcquire(t, m, time.Second, "k", "k", "")
	if keys := g.Keys(); len(keys) != 1 || keys[0] != "k" {
		t.Fatalf("键集应去重为 [k]，实际 %v", keys)
	}
	if _, ok := m.TryAcquire("k"); ok {
		t.Fatal("重复键申请应只持锁一次（第二次申请应失败）")
	}
	g.Release()
	m.mu.Lock()
	left := len(m.entries)
	m.mu.Unlock()
	if left != 0 {
		t.Fatalf("释放后应无残留条目，实际 %d 个", left)
	}
	if _, err := m.Acquire(context.Background(), "", ""); err == nil {
		t.Fatal("全空键集申请应报错")
	}
	if _, ok := m.TryAcquire(""); ok {
		t.Fatal("空键 TryAcquire 应失败")
	}
}

// TestNormalizeKeysSorted 排序与去重的稳定形态：输出按字典序、去重、保序稳定
func TestNormalizeKeysSorted(t *testing.T) {
	got := NormalizeKeys([]string{"c", "a", "b", "a", "c", ""})
	want := []string{"a", "b", "c"}
	if len(got) != len(want) {
		t.Fatalf("规范化结果 %v 应为 %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("规范化结果 %v 应为 %v", got, want)
		}
	}
	if !sort.StringsAreSorted(got) {
		t.Fatalf("规范化结果应有序: %v", got)
	}
}

// TestFileLockKeyForms 文件锁键形态：分隔符与大小写变体收敛同键（Windows 折叠语义，
// 非 Windows 平台大小写敏感）；不同库根不同键；工作目录键复用 backup 规范化口径
func TestFileLockKeyForms(t *testing.T) {
	workDir := `E:\Lib\Root`
	rel := `store/work/73/a.jpg`
	base := FileLockKey(workDir, rel)

	variant := FileLockKey(`E:/Lib/Root/`, `store\work\73\a.jpg`)
	if variant != base {
		t.Fatalf("分隔符/尾斜杠变体应收敛同键: %q vs %q", base, variant)
	}
	if runtime.GOOS == "windows" {
		if FileLockKey(`e:\lib\ROOT`, `STORE/WORK/73/A.JPG`) != base {
			t.Fatal("Windows 大小写变体应折叠为同键")
		}
	} else if FileLockKey(`e:\lib\ROOT`, `STORE/WORK/73/A.JPG`) == base {
		t.Fatal("非 Windows 平台大小写敏感，不应折叠为同键")
	}
	if FileLockKey(`E:\Other`, rel) == base {
		t.Fatal("不同库根的同名相对路径不得同键")
	}
	if !strings.Contains(base, "file\x00") {
		t.Fatalf("文件锁键应带 file 域前缀: %q", base)
	}
}

// TestWorkLockKeyForms 作品锁键形态：复合键原文承载、不同站点/作品互异
func TestWorkLockKeyForms(t *testing.T) {
	a := WorkLockKey("pixiv", "128937464")
	b := WorkLockKey("pixiv", "128937465")
	c := WorkLockKey("bilibili", "128937464")
	if a == b || a == c || b == c {
		t.Fatalf("不同复合键不得同键: %q %q %q", a, b, c)
	}
	if a != WorkLockKey("pixiv", "128937464") {
		t.Fatal("同复合键应稳定同键")
	}
	if !strings.HasPrefix(a, "work\x00") {
		t.Fatalf("作品锁键应带 work 域前缀: %q", a)
	}
}

// TestMutexTryAcquireNonBlocking TryAcquire 不排队：被持有立即失败，空闲立即成功
func TestMutexTryAcquireNonBlocking(t *testing.T) {
	m := NewMutex()
	g := mustAcquire(t, m, time.Second, "k")
	if _, ok := m.TryAcquire("k"); ok {
		t.Fatal("被持有键的 TryAcquire 应失败")
	}
	g.Release()
	g2, ok := m.TryAcquire("k")
	if !ok {
		t.Fatal("空闲键的 TryAcquire 应成功")
	}
	g2.Release()
}

// TestGuardReleaseIdempotent 重复释放幂等：多次 Release 不得二次递减（负计数/提前空闲）
func TestGuardReleaseIdempotent(t *testing.T) {
	m := NewMutex()
	g := mustAcquire(t, m, time.Second, "k", "j")
	g.Release()
	g.Release()
	g.Release()
	// 再申请两键应立即成功（未因重复递减提前空闲或错乱）
	g2 := mustAcquire(t, m, time.Second, "k", "j")
	g2.Release()
}
