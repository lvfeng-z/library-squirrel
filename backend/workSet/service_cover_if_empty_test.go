package workSet

import (
	"context"
	"database/sql"
	"testing"

	entity2 "github.com/library-squirrel/backend/base/model/entity"
)

// TestSetCoverWorkIfEmpty 封面「未设置才写」（决策2）：集无封面时写入并返回 true；已有封面不覆盖；
// 所指作品不在传递包含内返回 false、nil（静默跳过）；不存在的集不写且不报错；
// 用户通道 SetCoverWork 仍可无条件覆盖插件写入的封面
func TestSetCoverWorkIfEmpty(t *testing.T) {
	svc, db := newLifecycleService(t)
	ctx := context.Background()

	wsId := insertWorkAndGetId(t, svc, 1, "abc")
	newMember := func(sort int64) int64 {
		w := entity2.NewWork()
		if err := db.Create(w).Error; err != nil {
			t.Fatalf("建作品失败: %v", err)
		}
		rel := entity2.NewReWorkWorkSet()
		rel.WorkID = sql.NullInt64{Int64: w.GetID(), Valid: true}
		rel.WorkSetID = sql.NullInt64{Int64: wsId, Valid: true}
		rel.SortOrder = sql.NullInt64{Int64: sort, Valid: true}
		if err := db.Create(rel).Error; err != nil {
			t.Fatalf("挂成员失败: %v", err)
		}
		return w.GetID()
	}
	first, second := newMember(1), newMember(2)
	outsider := insertWorkRow(t, db) // 不属该集

	// 集无封面：写入
	written, err := svc.SetCoverWorkIfEmpty(ctx, wsId, first)
	if err != nil || !written {
		t.Fatalf("集无封面时应写入，written=%v err=%v", written, err)
	}
	if got, _ := svc.GetCoverWorkId(ctx, wsId); got != first {
		t.Fatalf("封面应为 %d，实际 %d", first, got)
	}

	// 已有封面：不覆盖
	written, err = svc.SetCoverWorkIfEmpty(ctx, wsId, second)
	if err != nil || written {
		t.Fatalf("集已有封面时不应写入，written=%v err=%v", written, err)
	}
	if got, _ := svc.GetCoverWorkId(ctx, wsId); got != first {
		t.Fatalf("封面应保持 %d，实际 %d", first, got)
	}

	// 不在传递包含内：false、nil（静默跳过，不报错）
	written, err = svc.SetCoverWorkIfEmpty(ctx, wsId, outsider)
	if err != nil || written {
		t.Fatalf("作品不在集内应静默返回 false,nil，written=%v err=%v", written, err)
	}

	// 不存在的集：不写、不报错
	written, err = svc.SetCoverWorkIfEmpty(ctx, 999999, first)
	if err != nil || written {
		t.Fatalf("集不存在时应静默不写，written=%v err=%v", written, err)
	}

	// 用户通道仍可无条件覆盖
	if err := svc.SetCoverWork(ctx, wsId, second); err != nil {
		t.Fatalf("用户通道设封面失败: %v", err)
	}
	if got, _ := svc.GetCoverWorkId(ctx, wsId); got != second {
		t.Fatalf("用户通道应覆盖封面为 %d，实际 %d", second, got)
	}
}
