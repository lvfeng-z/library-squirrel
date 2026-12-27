package work

// 阶段4 第四轮缺口回归（replace-reverify4 缺口 1，A13/A6 写面治理）：手动编辑
// （Work.Update → UpdateById）与提交窗互斥——按作品复合键取得资源变更共享互斥（与下载
// 提交窗/软删链同一单例），提交窗持有该键期间编辑等待、窗口结束后编辑生效，独立编辑不被
// 本轮提交响应覆盖；无稳定复合键身份的历史行按原链路直接更新。

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/library-squirrel/backend/base/model"
	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/database"
	"github.com/library-squirrel/backend/resourceMutation"
)

// mutexRecordingLocks 互斥消费记录包装：记录每次取得的键集，直委派真实互斥
type mutexRecordingLocks struct {
	inner *resourceMutation.Mutex
	mu    sync.Mutex
	keys  [][]string
}

func (w *mutexRecordingLocks) Acquire(ctx context.Context, keys ...string) (*resourceMutation.Guard, error) {
	guard, err := w.inner.Acquire(ctx, keys...)
	if err == nil && guard != nil {
		w.mu.Lock()
		w.keys = append(w.keys, guard.Keys())
		w.mu.Unlock()
	}
	return guard, err
}

func (w *mutexRecordingLocks) acquiredKeys() [][]string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([][]string(nil), w.keys...)
}

// updFakeRepo UpdateById 用仓储桩：预置行 + Updates 调用记录
type updFakeRepo struct {
	row     *entity.Work
	updates int
}

func (r *updFakeRepo) GetById(ctx context.Context, id int64) (*entity.Work, error) {
	if r.row != nil && r.row.GetID() == id {
		return r.row, nil
	}
	return nil, nil
}

func (r *updFakeRepo) GetDeletedById(ctx context.Context, id int64) (*entity.Work, error) {
	return nil, nil
}

func (r *updFakeRepo) Updates(ctx context.Context, work *entity.Work) error {
	r.updates++
	return nil
}

// —— 以下为 Repository 接口的未用方法桩（本测试仅消费读取/更新面）——

func (r *updFakeRepo) Create(ctx context.Context, work *entity.Work) error {
	panic("本测试未用: Create")
}

func (r *updFakeRepo) List(ctx context.Context, opt *database.QueryOption) ([]*entity.Work, error) {
	panic("本测试未用: List")
}

func (r *updFakeRepo) Count(ctx context.Context, opt *database.QueryOption) (int64, error) {
	panic("本测试未用: Count")
}

func (r *updFakeRepo) Delete(ctx context.Context, id int64) error { panic("本测试未用: Delete") }

func (r *updFakeRepo) DeleteUnscoped(ctx context.Context, id int64) error {
	panic("本测试未用: DeleteUnscoped")
}

func (r *updFakeRepo) ClearDeletedFlag(ctx context.Context, id int64) error {
	panic("本测试未用: ClearDeletedFlag")
}

func (r *updFakeRepo) ListDeletedBefore(ctx context.Context, expireBefore int64) ([]*entity.Work, error) {
	panic("本测试未用: ListDeletedBefore")
}

func (r *updFakeRepo) Page(ctx context.Context, opt *database.PageOption) (*model.Page[entity.Work], error) {
	panic("本测试未用: Page")
}

func (r *updFakeRepo) GetBySiteAndSiteWorkID(ctx context.Context, siteId int64, siteWorkId string) (*entity.Work, error) {
	panic("本测试未用: GetBySiteAndSiteWorkID")
}

func (r *updFakeRepo) ListBySiteAndSiteWorkIDs(ctx context.Context, siteIds []int64, siteWorkIds []string) ([]*entity.Work, error) {
	panic("本测试未用: ListBySiteAndSiteWorkIDs")
}

func (r *updFakeRepo) ListByIds(ctx context.Context, ids []int64) ([]*entity.Work, error) {
	panic("本测试未用: ListByIds")
}

func (r *updFakeRepo) UpdateLastViewBatch(ctx context.Context, ids []int64, lastView int64) error {
	panic("本测试未用: UpdateLastViewBatch")
}

func (r *updFakeRepo) GetSitePluginIdentity(ctx context.Context, siteId int64) (*SitePluginIdentity, error) {
	panic("本测试未用: GetSitePluginIdentity")
}

// updFakeSiteReader 站点读取桩
type updFakeSiteReader struct{}

func (updFakeSiteReader) GetById(ctx context.Context, id int64) (*entity.Site, error) {
	s := entity.NewSite()
	s.SiteKey = "test-site"
	return s, nil
}

func (updFakeSiteReader) GetByKey(ctx context.Context, siteKey string) (*entity.Site, error) {
	return nil, errors.New("未注册站点键")
}

// TestUpdateByIdAcquiresWorkIdentityMutex 编辑按作品复合键取得互斥并在更新后释放：
// 持有的键恰为 resourceMutation.WorkLockKey(siteKey, siteWorkID)，与下载提交窗同一键域
func TestUpdateByIdAcquiresWorkIdentityMutex(t *testing.T) {
	row := entity.NewWork()
	row.SetID(77)
	row.SiteID = nullInt64(1)
	row.SiteWorkID = nullString("sw77")
	repo := &updFakeRepo{row: row}
	mu := resourceMutation.NewMutex()
	wrapper := &mutexRecordingLocks{inner: mu}
	svc := &Service{repo: repo, siteReader: updFakeSiteReader{}, mutationLocks: wrapper}

	if err := svc.UpdateById(context.Background(), row); err != nil {
		t.Fatalf("编辑应成功: %v", err)
	}
	if repo.updates != 1 {
		t.Fatalf("编辑应落到仓储一次，实际 %d", repo.updates)
	}
	got := wrapper.acquiredKeys()
	if len(got) != 1 || len(got[0]) != 1 || got[0][0] != resourceMutation.WorkLockKey("test-site", "sw77") {
		t.Fatalf("编辑应按作品复合键取得互斥: %v", got)
	}
	// 释放核验：更新返回后同键可立即取得（未泄漏持有）
	if g, ok := mu.TryAcquire(resourceMutation.WorkLockKey("test-site", "sw77")); !ok {
		t.Fatal("更新返回后互斥应已释放（defer Release 未生效则同键不可得）")
	} else {
		g.Release()
	}
}

// TestUpdateByIdWaitsWhileCommitWindowHoldsKey 提交窗持有同键期间编辑等待（互斥生效）：
// 窗口先取得键 → 编辑不落仓储（阻塞等待）→ 窗口释放 → 编辑完成落仓储（用户编辑后到、
// 不被本轮提交覆盖的互斥语义）
func TestUpdateByIdWaitsWhileCommitWindowHoldsKey(t *testing.T) {
	row := entity.NewWork()
	row.SetID(78)
	row.SiteID = nullInt64(1)
	row.SiteWorkID = nullString("sw78")
	repo := &updFakeRepo{row: row}
	mu := resourceMutation.NewMutex()
	svc := &Service{repo: repo, siteReader: updFakeSiteReader{}, mutationLocks: mu}

	// 提交窗侧先持键（提交窗互斥键域一致）
	window, ok := mu.TryAcquire(resourceMutation.WorkLockKey("test-site", "sw78"))
	if !ok {
		t.Fatal("前置持键失败")
	}
	done := make(chan error, 1)
	go func() { done <- svc.UpdateById(context.Background(), row) }()
	time.Sleep(300 * time.Millisecond)
	if repo.updates != 0 {
		t.Fatal("提交窗持键期间编辑不得落仓储（应等待互斥）")
	}
	select {
	case err := <-done:
		t.Fatalf("编辑不应在窗口持键期间完成: %v", err)
	default:
	}
	window.Release()
	if err := <-done; err != nil {
		t.Fatalf("窗口释放后编辑应完成: %v", err)
	}
	if repo.updates != 1 {
		t.Fatalf("窗口释放后编辑应落仓储一次，实际 %d", repo.updates)
	}
}

// TestUpdateByIdWithoutStableIdentitySkipsLock 无稳定复合键身份（站点行缺失）无互斥面，
// 编辑按原链路直接更新
func TestUpdateByIdWithoutStableIdentitySkipsLock(t *testing.T) {
	row := entity.NewWork()
	row.SetID(79)
	row.SiteID = nullInt64(1)
	row.SiteWorkID = nullString("") // 复合键缺失
	repo := &updFakeRepo{row: row}
	mu := resourceMutation.NewMutex()
	wrapper := &mutexRecordingLocks{inner: mu}
	svc := &Service{repo: repo, siteReader: updFakeSiteReader{}, mutationLocks: wrapper}

	if err := svc.UpdateById(context.Background(), row); err != nil {
		t.Fatalf("无稳定身份的编辑应直接更新: %v", err)
	}
	if repo.updates != 1 || len(wrapper.acquiredKeys()) != 0 {
		t.Fatalf("无互斥面应零取锁一次更新: updates=%d keys=%v", repo.updates, wrapper.acquiredKeys())
	}
}

func nullInt64(v int64) sql.NullInt64 { return sql.NullInt64{Int64: v, Valid: true} }

func nullString(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }
