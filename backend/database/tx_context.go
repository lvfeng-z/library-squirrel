package database

import (
	"context"

	"gorm.io/gorm"
)

// txKeyType 事务 context key 类型（不导出，防止外部直接操作）
type txKeyType struct{}

// TxKey 用于在 context 中存取 *gorm.DB 事务实例的 key
var TxKey = txKeyType{}

// DBFromContext 从 context 中获取事务 DB，无事务时返回 defaultDB。
// 返回值一律带 ctx（方案 4.1「先改通用 DBFromContext 确保带上 ctx」，阶段4a 落实）：
// 绑定到本次调用的 ctx——取消/超时随语句执行传播；事务分支仅刷新 Statement.Context，
// 事务连接所有权与提交权不变（WithTransactionContext 沿用同一实例语义）
func DBFromContext(ctx context.Context, defaultDB *gorm.DB) *gorm.DB {
	if tx, ok := ctx.Value(TxKey).(*gorm.DB); ok && tx != nil {
		return tx.WithContext(ctx)
	}
	return defaultDB.WithContext(ctx)
}
