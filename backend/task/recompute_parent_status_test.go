package task

// 启动父状态重聚合：恢复链写完叶终态后，父任务状态从叶状态全量重算（旧父行可能是
// 中断前的过渡状态）；单向失败/部分成功/全成功/存在暂停等聚合口径与 RefreshTaskStatus 一致。

import (
	"context"
	"testing"

	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/migration"
)

func TestRecomputeParentStatusesFromLeaves(t *testing.T) {
	if testing.Short() {
		t.Skip("内存 SQLite 依赖 CGO")
	}
	db, err := migration.OpenTestDB()
	if err != nil {
		t.Skipf("环境无 CGO SQLite，跳过: %v", err)
	}
	repo := NewRepository(db, nil, nil)
	rows := []*entity.Task{
		// 父 1 旧状态 Processing；两叶均 Finished → Finished
		newRefreshTaskRow(101, 0, true, TaskStatusProcessing),
		newRefreshTaskRow(102, 101, false, TaskStatusFinished),
		newRefreshTaskRow(103, 101, false, TaskStatusFinished),
		// 父 2 旧状态 Failed；叶 Finished+Failed → PartlyFinished
		newRefreshTaskRow(201, 0, true, TaskStatusFailed),
		newRefreshTaskRow(202, 201, false, TaskStatusFinished),
		newRefreshTaskRow(203, 201, false, TaskStatusFailed),
		// 父 3 旧状态 Processing；两叶 Failed → Failed
		newRefreshTaskRow(301, 0, true, TaskStatusProcessing),
		newRefreshTaskRow(302, 301, false, TaskStatusFailed),
		newRefreshTaskRow(303, 301, false, TaskStatusFailed),
		// 父 4 旧状态 Processing；一叶 Finished 一叶 Paused → Paused
		newRefreshTaskRow(401, 0, true, TaskStatusProcessing),
		newRefreshTaskRow(402, 401, false, TaskStatusFinished),
		newRefreshTaskRow(403, 401, false, TaskStatusPaused),
		// 叶子行（无子）保持原状态不受影响
		newRefreshTaskRow(501, 0, false, TaskStatusFailed),
	}
	if err := db.Create(&rows).Error; err != nil {
		t.Fatalf("播种任务行失败: %v", err)
	}
	affected, err := repo.RecomputeParentStatusesFromLeaves(context.Background())
	if err != nil {
		t.Fatalf("父状态重算失败: %v", err)
	}
	want := map[int64]TaskStatusEnum{
		101: TaskStatusFinished, 201: TaskStatusPartlyFinished, 301: TaskStatusFailed, 401: TaskStatusPaused,
		501: TaskStatusFailed,
	}
	for id, w := range want {
		st := statusOrNull(t, db, id)
		if !st.Valid || TaskStatusEnum(st.Int64) != w {
			t.Errorf("任务 %d 状态不符: want %v got %+v", id, w, st)
		}
	}
	if affected < 4 {
		t.Errorf("应重算至少 4 个父任务行，实际 %d", affected)
	}
	// 幂等：第二次重算结果不变
	if _, err := repo.RecomputeParentStatusesFromLeaves(context.Background()); err != nil {
		t.Fatalf("重复重算失败: %v", err)
	}
	for id, w := range want {
		if st := statusOrNull(t, db, id); !st.Valid || TaskStatusEnum(st.Int64) != w {
			t.Errorf("重复重算后任务 %d 状态不符: want %v got %+v", id, w, st)
		}
	}
}
