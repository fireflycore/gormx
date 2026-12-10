package tx

import (
	"context"
	"database/sql"
	"sync"

	"gorm.io/gorm"
)

// txContextKey 是包私有 context key，防止外部伪造事务状态。
type txContextKey struct{}

// dbIdentityToken 在无法从 *gorm.DB 提取底层 *sql.DB（如特殊自定义 ConnPool）时提供唯一实例标识。
// 必须占用实际内存，避免不同零大小对象的地址相同而绕过跨库校验。
type dbIdentityToken struct{ marker byte }

// dbIdentity 表示不可伪造的目标数据库实例标识。
// 对于标准 GORM 实例，优先绑定底层 *sql.DB 连接池指针，不同数据库或独立连接池天然互斥。
type dbIdentity struct {
	sqlDB    *sql.DB
	fallback *dbIdentityToken
}

func (id dbIdentity) equal(other dbIdentity) bool {
	if id.sqlDB != nil || other.sqlDB != nil {
		return id.sqlDB != nil && id.sqlDB == other.sqlDB
	}
	return id.fallback != nil && id.fallback == other.fallback
}

// unitOfWork 保存单个物理事务的运行期状态与提交后回调。
// 所有可变状态由 mu 保护，并在最外层回调结束后立即废止，避免泄漏给后台协程复用。
type unitOfWork struct {
	id   dbIdentity
	opts *sql.TxOptions
	// parent 仅用于受控保存点，保证子 Context 不能越过父事务生命周期。
	parent *unitOfWork

	mu           sync.Mutex
	tx           *gorm.DB
	active       bool
	rollbackOnly bool
	rollbackErr  error
	hooks        []func(context.Context)
}

func newUnitOfWork(id dbIdentity, tx *gorm.DB, opts *sql.TxOptions) *unitOfWork {
	var copiedOpts *sql.TxOptions
	if opts != nil {
		v := *opts
		copiedOpts = &v
	}
	return &unitOfWork{
		id:     id,
		opts:   copiedOpts,
		tx:     tx,
		active: true,
	}
}

func unitOfWorkFromContext(ctx context.Context) *unitOfWork {
	if ctx == nil {
		return nil
	}
	uow, _ := ctx.Value(txContextKey{}).(*unitOfWork)
	return uow
}

// resolveTx 校验 DB 身份与活跃状态，并返回绑定当前事务的 *gorm.DB。
func (u *unitOfWork) resolveTx(expected dbIdentity) (*gorm.DB, error) {
	if !u.id.equal(expected) {
		return nil, ErrDBMismatch
	}
	if u.parent != nil && !u.parent.isActiveFor(expected) {
		return nil, ErrTxExpired
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.active || u.tx == nil {
		return nil, ErrTxExpired
	}
	return u.tx, nil
}

// validateNested 校验嵌套事务的 DB 身份、活跃状态与选项兼容性。
func (u *unitOfWork) validateNested(expected dbIdentity, opts *sql.TxOptions) error {
	if !u.id.equal(expected) {
		return ErrDBMismatch
	}
	if u.parent != nil && !u.parent.isActiveFor(expected) {
		return ErrTxExpired
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.active || u.tx == nil {
		return ErrTxExpired
	}
	if opts != nil && !txOptionsEqual(u.opts, opts) {
		// 同库的嵌套事务申请失败也必须阻止外层提交，即使调用方吞掉错误。
		u.rollbackOnly = true
		if u.rollbackErr == nil {
			u.rollbackErr = ErrTxOptionsConflict
		}
		return ErrTxOptionsConflict
	}
	return nil
}

// isActiveFor 判断当前 UoW 是否属于目标 DB 且仍处于活跃状态。
func (u *unitOfWork) isActiveFor(expected dbIdentity) bool {
	if !u.id.equal(expected) {
		return false
	}
	if u.parent != nil && !u.parent.isActiveFor(expected) {
		return false
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.active && u.tx != nil
}

// markRollbackOnly 将活跃事务标记为只回滚，保留首个触发原因。
func (u *unitOfWork) markRollbackOnly(expected dbIdentity, reason error) error {
	if !u.id.equal(expected) {
		return ErrDBMismatch
	}
	if u.parent != nil && !u.parent.isActiveFor(expected) {
		return ErrTxExpired
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.active || u.tx == nil {
		return ErrTxExpired
	}
	u.rollbackOnly = true
	if u.rollbackErr == nil && reason != nil {
		u.rollbackErr = reason
	}
	return nil
}

// addAfterCommit 在事务仍活跃且 DB 身份匹配时注册提交后钩子。
func (u *unitOfWork) addAfterCommit(expected dbIdentity, fn func(context.Context)) error {
	return u.addAfterCommitHooks(expected, []func(context.Context){fn})
}

func (u *unitOfWork) addAfterCommitHooks(expected dbIdentity, hooks []func(context.Context)) error {
	if !u.id.equal(expected) {
		return ErrDBMismatch
	}
	if u.parent != nil && !u.parent.isActiveFor(expected) {
		return ErrTxExpired
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.active || u.tx == nil {
		return ErrTxExpired
	}
	u.hooks = append(u.hooks, hooks...)
	return nil
}

// finish 废止当前 UoW 状态，切断后续通过过期 Context 复用事务句柄或注册钩子的路径，
// 并返回用于最外层提交/回滚的物理事务句柄、rollback-only 状态与钩子快照。
func (u *unitOfWork) finish() (*gorm.DB, bool, error, []func(context.Context)) {
	u.mu.Lock()
	defer u.mu.Unlock()

	tx := u.tx
	rollbackOnly := u.rollbackOnly
	rollbackErr := u.rollbackErr
	hooks := u.hooks

	u.active = false
	u.tx = nil
	u.hooks = nil

	return tx, rollbackOnly, rollbackErr, hooks
}

func txOptionsEqual(outer, inner *sql.TxOptions) bool {
	if inner == nil {
		return true
	}
	if outer == nil {
		return inner.Isolation == sql.LevelDefault && !inner.ReadOnly
	}
	return outer.Isolation == inner.Isolation && outer.ReadOnly == inner.ReadOnly
}
