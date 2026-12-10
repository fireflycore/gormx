package tx

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
)

var savePointSequence atomic.Uint64

// InSavePoint 在活跃本地事务中建立受控子作用域，不开启第二个物理事务。
// 子作用域的业务写、rollback-only 和 AfterCommit 钩子一起成功或回滚；
// 成功的钩子合并到父作用域，仍只在根事务提交后执行。
// 子作用域内普通 InTx 的错误只标记该子作用域，绝不清除父事务已有的 rollback-only。
// fn 必须使用传入的 scopeCtx；保存点及同一物理事务上的其他操作必须串行执行。
func (m *Manager) InSavePoint(ctx context.Context, fn func(scopeCtx context.Context) error) error {
	if m == nil || m.db == nil {
		return ErrNilDB
	}
	if fn == nil {
		return ErrNilFunc
	}
	parent := unitOfWorkFromContext(ctx)
	if parent == nil {
		return ErrNoActiveTx
	}
	db, err := m.TxDB(ctx)
	if err != nil {
		return err
	}
	name := fmt.Sprintf("gormx_scope_%d", savePointSequence.Add(1))
	if err := db.Exec("SAVEPOINT " + name).Error; err != nil {
		_ = parent.markRollbackOnly(m.identity, err)
		return err
	}

	child := newUnitOfWork(m.identity, db, parent.opts)
	child.parent = parent
	scopeCtx := context.WithValue(ctx, txContextKey{}, child)
	completed := false
	defer func() {
		if !completed {
			// 保留普通嵌套事务的 panic/Goexit 保障：即使上层 recover，父事务也不得提交。
			child.finish()
			_ = parent.markRollbackOnly(m.identity, ErrTxPanicked)
		}
	}()

	fnErr := fn(scopeCtx)
	_, rollbackOnly, rollbackReason, hooks := child.finish()
	completed = true
	if fnErr == nil && rollbackOnly {
		fnErr = ErrRollbackOnly
		if rollbackReason != nil {
			fnErr = fmt.Errorf("%w: %w", ErrRollbackOnly, rollbackReason)
		}
	}
	if fnErr != nil {
		if err := db.Exec("ROLLBACK TO SAVEPOINT " + name).Error; err != nil {
			_ = parent.markRollbackOnly(m.identity, err)
			return errors.Join(fnErr, fmt.Errorf("gormx/tx: rollback savepoint: %w", err))
		}
	}
	if err := db.Exec("RELEASE SAVEPOINT " + name).Error; err != nil {
		_ = parent.markRollbackOnly(m.identity, err)
		return errors.Join(fnErr, fmt.Errorf("gormx/tx: release savepoint: %w", err))
	}
	if fnErr != nil {
		return fnErr
	}
	return parent.addAfterCommitHooks(m.identity, hooks)
}
