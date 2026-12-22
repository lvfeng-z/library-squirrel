package database

import (
	"context"

	"gorm.io/gorm"
)

// TxFunc 事务执行函数
type TxFunc func(tx *gorm.DB) error

// WithTransaction 执行事务
func WithTransaction(db *gorm.DB, fn TxFunc) error {
	return db.Transaction(fn)
}

// WithTransactionContext 带context的事务执行。ctx 已携带事务（TxKey）时沿用既有
// 事务与 GORM 保存点语义（方案 4.1）：fn 在既有事务实例上执行（嵌套为保存点，
// 成功仅释放保存点、提交权归实际开启者，所有权不转移）；不支持的形态（既有事务
// 上下文上经统一入口再开新事务——会第二次争用唯一写连接）在代理层显式拒绝。
// 无事务 ctx 时开启新事务
func WithTransactionContext(ctx context.Context, db *gorm.DB, fn TxFunc) error {
	if tx, ok := ctx.Value(TxKey).(*gorm.DB); ok && tx != nil {
		return tx.WithContext(ctx).Transaction(fn)
	}
	return db.WithContext(ctx).Transaction(fn)
}

// Transaction 事务封装
type Transaction struct {
	db *gorm.DB
}

// NewTransaction 创建事务封装
func NewTransaction(db *gorm.DB) *Transaction {
	return &Transaction{db: db}
}

// Exec 执行事务（ctx 带事务时沿用既有事务与保存点语义，见 WithTransactionContext）
func (t *Transaction) Exec(ctx context.Context, fn TxFunc) error {
	return WithTransactionContext(ctx, t.db, fn)
}
