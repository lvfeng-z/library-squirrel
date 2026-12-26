package journal

import (
	"context"
	"testing"

	"github.com/library-squirrel/backend/base/model/entity"
)

// TestAppendOnceDedupeSameKey 接收端同事务唯一键去重：同一事件键重复投递只产生一条账行
// （一次业务效果）；不同事件键照常写入；去重行与账行同事务落定。
func TestAppendOnceDedupeSameKey(t *testing.T) {
	svc, repo := newTestService(t)
	ctx := context.Background()
	key := "exec-1:work_ingested:500"

	wrote, err := svc.AppendOnce(ctx, key, entity.JournalDomainIngest, EventTypeWorkIngested, 500, `{"workId":500,"title":"t"}`)
	if err != nil || !wrote {
		t.Fatalf("首次投递应写入账行: wrote=%v err=%v", wrote, err)
	}
	wrote2, err := svc.AppendOnce(ctx, key, entity.JournalDomainIngest, EventTypeWorkIngested, 500, `{"workId":500,"title":"t"}`)
	if err != nil || wrote2 {
		t.Fatalf("重复投递应被唯一键去重、不再次写入账行: wrote=%v err=%v", wrote2, err)
	}
	if n := countRows(t, repo); n != 1 {
		t.Fatalf("重复投递后账行应仍为 1，实际 %d", n)
	}

	// 不同事件键照常产生新账行
	wrote3, err := svc.AppendOnce(ctx, "exec-1:work_ingested:501", entity.JournalDomainIngest, EventTypeWorkIngested, 501, `{}`)
	if err != nil || !wrote3 {
		t.Fatalf("不同事件键应写入: wrote=%v err=%v", wrote3, err)
	}
	if n := countRows(t, repo); n != 2 {
		t.Fatalf("不同事件键应产生新账行，实际 %d", n)
	}
	var dedupeRows int64
	if err := repo.GORM().Model(entity.NewJournalEventDedupe()).Count(&dedupeRows).Error; err != nil {
		t.Fatalf("去重行计数失败: %v", err)
	}
	if dedupeRows != 2 {
		t.Fatalf("去重行应有 2 条（每个事件键一条），实际 %d", dedupeRows)
	}
}
