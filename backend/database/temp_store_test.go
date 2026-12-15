package database

// 连接级临时存储设置的重建验证：temp_store=MEMORY 由连接钩子在每条物理连接上执行，
// 本测试强制让使用中的首条物理连接真实关闭，再验证同一连接池重建出的新连接读回值
// 仍为内存模式——SQLite 按连接生效的参数在连接重建时静默丢失即回归原缺陷，此处锚定
// 「重建不丢参数」。
//
// 强制淘汰手法：连接池生产配置 MaxOpenConns=1/MaxIdleConns=1 下，空闲连接不会真实
// 关闭；测试临时把空闲上限置零使钉住的连接归还即被池丢弃（统计计数 Closes 递增证明
// 物理关闭发生），随后恢复生产配置。

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// TestTempStoreMemorySurvivesConnectionRebuild 物理连接真实关闭后，连接池新建连接
// 的 temp_store 读回值仍为内存模式(2)
func TestTempStoreMemorySurvivesConnectionRebuild(t *testing.T) {
	if testing.Short() {
		t.Skip("SQLite 驱动依赖 CGO")
	}
	if err := Init(filepath.Join(t.TempDir(), "tempstore.db")); err != nil {
		t.Fatalf("初始化数据库失败: %v", err)
	}
	sqlDB, err := GetDB().DB()
	if err != nil {
		t.Fatalf("获取底层 DB 失败: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 首条物理连接：钉住并读回，确认初始状态为内存模式(2)
	first, err := sqlDB.Conn(ctx)
	if err != nil {
		t.Fatalf("钉住首条物理连接失败: %v", err)
	}
	assertTempStoreMemory(t, ctx, first, "首条物理连接")

	// 强制淘汰：临时置零空闲上限，归还即真实关闭；MaxIdleClosed 统计计数证明关闭发生
	closesBefore := sqlDB.Stats().MaxIdleClosed
	sqlDB.SetMaxIdleConns(0)
	first.Close()
	closesAfter := sqlDB.Stats().MaxIdleClosed
	if closesAfter-closesBefore != 1 {
		t.Fatalf("首条物理连接应已真实关闭，MaxIdleClosed 计数差 %d", closesAfter-closesBefore)
	}
	sqlDB.SetMaxIdleConns(1) // 恢复生产连接池配置

	// 重建验证：连接池新建物理连接，读回仍为内存模式
	rebuilt, err := sqlDB.Conn(ctx)
	if err != nil {
		t.Fatalf("连接池重建物理连接失败: %v", err)
	}
	assertTempStoreMemory(t, ctx, rebuilt, "重建物理连接")
	rebuilt.Close() // 单连接池下先归还，后续 GORM 通路才有连接可用

	// GORM 通路复核：生产访问路径上的读回同样为内存模式
	var store int64
	if err := GetDB().Raw("PRAGMA temp_store").Scan(&store).Error; err != nil {
		t.Fatalf("GORM 通路读回 temp_store 失败: %v", err)
	}
	if store != 2 {
		t.Fatalf("GORM 通路 temp_store 读回值 %d，非内存模式(2)", store)
	}

	// 释放库文件句柄，随后的 t.TempDir 清理才能删除产物
	if err := Close(); err != nil {
		t.Fatalf("关闭数据库失败: %v", err)
	}
}

// assertTempStoreMemory 在指定物理连接上读回 PRAGMA temp_store 并断言为内存模式(2)
func assertTempStoreMemory(t *testing.T, ctx context.Context, conn *sql.Conn, label string) {
	t.Helper()
	var store int64
	if err := conn.QueryRowContext(ctx, "PRAGMA temp_store").Scan(&store); err != nil {
		t.Fatalf("%s读回 temp_store 失败: %v", label, err)
	}
	if store != 2 {
		t.Fatalf("%s的 temp_store 读回值 %d，非内存模式(2)", label, store)
	}
}
