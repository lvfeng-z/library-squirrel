package migration

// 下载提交记录表（download_commit_journal）的向前升级测试：旧库（无该表）执行启动
// 迁移后新表存在且初始为空、存量任务保持完整、唯一索引就位、重复迁移幂等。

import (
	"database/sql"
	"testing"

	"github.com/library-squirrel/backend/base/model/entity"
)

func TestDownloadCommitJournalMigrationForwardUpgrade(t *testing.T) {
	db, err := OpenTestDB()
	if err != nil {
		t.Skipf("测试库不可用: %v", err)
	}

	// 旧库形态：没有下载提交记录表（用已迁移库删除该表模拟升级前库）
	if err := db.Exec("DROP TABLE download_commit_journal").Error; err != nil {
		t.Fatalf("模拟旧库删除新表失败: %v", err)
	}
	var before int64
	if err := db.Raw("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='download_commit_journal'").Scan(&before).Error; err != nil {
		t.Fatalf("查询旧库表清单失败: %v", err)
	}
	if before != 0 {
		t.Fatalf("模拟旧库应无 download_commit_journal 表，实际 %d", before)
	}

	// 存量任务行
	legacy := entity.NewTask()
	legacy.SetID(9001)
	legacy.TaskName = sql.NullString{String: "升级前的任务", Valid: true}
	legacy.Status = 4
	if err := db.Create(legacy).Error; err != nil {
		t.Fatalf("播种存量任务失败: %v", err)
	}

	// 启动迁移：补建新表
	if err := AutoMigrate(db); err != nil {
		t.Fatalf("升级迁移失败: %v", err)
	}
	var tableCount int64
	if err := db.Raw("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='download_commit_journal'").Scan(&tableCount).Error; err != nil || tableCount != 1 {
		t.Fatalf("升级后应存在 download_commit_journal 表，实际 %d err=%v", tableCount, err)
	}
	var rows int64
	if err := db.Raw("SELECT COUNT(*) FROM download_commit_journal").Scan(&rows).Error; err != nil || rows != 0 {
		t.Fatalf("升级后新表应初始为空，实际 %d err=%v", rows, err)
	}
	// 唯一索引就位（执行编号全局唯一、叶任务唯一）
	for _, index := range []string{"idx_download_commit_execution_id", "idx_download_commit_task_id"} {
		var cnt int64
		if err := db.Raw("SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?", index).Scan(&cnt).Error; err != nil || cnt != 1 {
			t.Fatalf("升级后应存在唯一索引 %s，实际 %d err=%v", index, cnt, err)
		}
	}
	// 存量任务保持完整
	var got struct {
		Status   int
		TaskName sql.NullString
	}
	if err := db.Raw("SELECT status, task_name FROM task WHERE id = ?", 9001).Scan(&got).Error; err != nil {
		t.Fatalf("查询存量任务失败: %v", err)
	}
	if got.Status != 4 || !got.TaskName.Valid || got.TaskName.String != "升级前的任务" {
		t.Fatalf("存量任务应保持不变，实际 %+v", got)
	}
	// 再次迁移幂等：不报错、新表仍为空、存量行仍在
	if err := AutoMigrate(db); err != nil {
		t.Fatalf("重复迁移应幂等: %v", err)
	}
	if err := db.Raw("SELECT COUNT(*) FROM download_commit_journal").Scan(&rows).Error; err != nil || rows != 0 {
		t.Fatalf("重复迁移后新表仍应为空，实际 %d err=%v", rows, err)
	}
}
