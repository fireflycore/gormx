package tx

import (
	"context"

	"gorm.io/gorm"
)

// WithContext 为链式查询提供当前连接。跨库或过期时返回带原始错误的独立会话。
func (m *Manager) WithContext(ctx context.Context) *gorm.DB {
	db, err := m.DB(ctx)
	if err == nil {
		return db
	}

	// 隔离默认连接，避免 GORM 在写入前开启默认事务或绕过错误执行 SQL。
	db = m.db.Session(&gorm.Session{Context: ctx, SkipDefaultTransaction: true})
	db.Config.ConnPool = nil
	db.Statement.ConnPool = nil
	db.AddError(err)
	return db
}

// Transaction 用于单个仓储内的多条 SQL。与 InTx 共用事务和回滚规则。
func (m *Manager) Transaction(ctx context.Context, fn func(*gorm.DB) error) error {
	if fn == nil {
		return ErrNilFunc
	}
	return m.InTx(ctx, func(txCtx context.Context) error {
		db, err := m.TxDB(txCtx)
		if err != nil {
			return err
		}
		return fn(db)
	})
}
