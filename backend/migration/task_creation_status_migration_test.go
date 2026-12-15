package migration

import (
	"strings"
	"testing"

	"gorm.io/gorm"
)

// TestTaskCreationStatusSchema task.creation_status 列形态与未完成树部分索引（完整迁移管线后）：
//   - 列 NOT NULL DEFAULT 0——默认值兜底旧数据：升级库的全量既有任务行（含历史正常任务）
//     按默认值可执行，不经实体写入的原生 INSERT 省略该列时同样落 0；
//   - 部分索引只覆盖未完成行（creation_status <> 0），执行入口守卫与启动恢复接管圈定
//     创建中/待清理父行走索引区间探测；AutoMigrate 不管部分索引，索引经命名迁移手写建；
//   - 二次迁移幂等。
func TestTaskCreationStatusSchema(t *testing.T) {
	if testing.Short() {
		t.Skip("内存 SQLite 依赖 CGO")
	}
	db, err := OpenTestDB()
	if err != nil {
		t.Skipf("环境无 CGO SQLite，跳过: %v", err)
	}
	assertCreationStatusSchema(t, db)

	// 存量兜底：原生 INSERT 省略 creation_status 列（模拟升级前写入的历史行形态），读回默认 0
	if err := db.Exec(`INSERT INTO task (id, create_time, update_time) VALUES (9001, 0, 0)`).Error; err != nil {
		t.Fatalf("插入省略创建状态的 task 行失败: %v", err)
	}
	var legacyCreation int64
	if err := db.Raw(`SELECT creation_status FROM task WHERE id = 9001`).Scan(&legacyCreation).Error; err != nil {
		t.Fatalf("读回存量行创建状态失败: %v", err)
	}
	if legacyCreation != 0 {
		t.Fatalf("存量行创建状态应按列默认值可执行（0），得到 %d", legacyCreation)
	}

	// 部分索引行为：创建中行被索引覆盖
	if err := db.Exec(`INSERT INTO task (id, create_time, update_time, creation_status) VALUES (9002, 0, 0, 1)`).Error; err != nil {
		t.Fatalf("插入创建中 task 行失败: %v", err)
	}
	var unfinished int64
	if err := db.Raw(`SELECT COUNT(*) FROM task INDEXED BY idx_task_creation_unfinished WHERE creation_status <> 0`).Scan(&unfinished).Error; err != nil {
		t.Fatalf("经部分索引查询未完成行失败: %v", err)
	}
	if unfinished != 1 {
		t.Fatalf("部分索引应只覆盖创建中/待清理行（1 条），得到 %d", unfinished)
	}

	// 二次迁移幂等（IF NOT EXISTS）
	if err := AutoMigrate(db); err != nil {
		t.Fatalf("二次迁移应幂等，实际失败: %v", err)
	}
	assertCreationStatusSchema(t, db)
}

// assertCreationStatusSchema 断言列形态（NOT NULL DEFAULT 0）与部分索引在册（键列
// creation_status、带未完成行 WHERE 子句）。
func assertCreationStatusSchema(t *testing.T, db *gorm.DB) {
	t.Helper()
	var colCount int
	if err := db.Raw(`SELECT COUNT(*) FROM pragma_table_info('task') WHERE name = 'creation_status' AND "notnull" = 1 AND dflt_value = '0'`).Scan(&colCount).Error; err != nil {
		t.Fatalf("查 task.creation_status 列形态失败: %v", err)
	}
	if colCount != 1 {
		t.Fatalf("期望 task.creation_status 列为 NOT NULL DEFAULT 0，实际形态不符（命中 %d）", colCount)
	}
	var idxCount int
	if err := db.Raw(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND tbl_name = 'task' AND name = 'idx_task_creation_unfinished'`).Scan(&idxCount).Error; err != nil {
		t.Fatalf("查 sqlite_master 失败: %v", err)
	}
	if idxCount != 1 {
		t.Fatalf("期望 sqlite_master 在册 idx_task_creation_unfinished 索引，实际 %d 个", idxCount)
	}
	var indexSql string
	if err := db.Raw(`SELECT sql FROM sqlite_master WHERE name = 'idx_task_creation_unfinished'`).Scan(&indexSql).Error; err != nil {
		t.Fatalf("查部分索引 DDL 失败: %v", err)
	}
	if !strings.Contains(indexSql, "WHERE") || !strings.Contains(indexSql, "creation_status") {
		t.Fatalf("期望部分索引带未完成行谓词（WHERE creation_status），得到 DDL: %s", indexSql)
	}
}
