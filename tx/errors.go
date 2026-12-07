package tx

import "errors"

var (
	// ErrNilDB 表示创建事务管理器时未提供有效的根 *gorm.DB 实例。
	ErrNilDB = errors.New("gormx/tx: nil gorm db")

	// ErrTxDBAsRoot 表示传入 NewManager 的 *gorm.DB 已处于事务中，不能作为根 DB 绑定。
	ErrTxDBAsRoot = errors.New("gormx/tx: transactional gorm db cannot be used as root db")

	// ErrNilFunc 表示调用 InTx 时未提供事务执行函数。
	ErrNilFunc = errors.New("gormx/tx: nil transaction callback")

	// ErrNoActiveTx 表示当前 context 中不存在活跃的本地事务。
	ErrNoActiveTx = errors.New("gormx/tx: no active transaction in context")

	// ErrDBMismatch 表示当前 context 中携带的事务属于其他数据库实例，拒绝跨库复用或静默降级。
	ErrDBMismatch = errors.New("gormx/tx: transaction belongs to a different database instance")

	// ErrTxExpired 表示当前 context 中携带的事务已结束（已提交或已回滚），拒绝继续复用。
	ErrTxExpired = errors.New("gormx/tx: transaction context has expired")

	// ErrRollbackOnly 表示当前事务已被标记为只回滚（例如内层事务失败或 panic），最外层提交被强制拒绝。
	ErrRollbackOnly = errors.New("gormx/tx: transaction marked rollback-only")

	// ErrTxPanicked 表示嵌套事务回调发生 panic，用于标记外层事务为 rollback-only。
	ErrTxPanicked = errors.New("gormx/tx: nested transaction panicked")

	// ErrTxOptionsConflict 表示嵌套事务传入了与最外层事务冲突的 sql.TxOptions。
	ErrTxOptionsConflict = errors.New("gormx/tx: nested transaction options conflict with outer transaction")
)
