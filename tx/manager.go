package tx

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"

	"gorm.io/gorm"
)

// Transaction 供业务用例编排跨仓储事务，不暴露数据库连接或保存点。
type Transaction interface {
	// InTx 开启或复用同库事务。
	InTx(ctx context.Context, fn func(context.Context) error) error
	// InRootTx 必须独占提交边界，已有事务时拒绝执行。
	InRootTx(ctx context.Context, fn func(context.Context) error) error
	// InRootTxWithOptions 为根事务指定隔离级别和只读选项。
	InRootTxWithOptions(ctx context.Context, opts *sql.TxOptions, fn func(context.Context) error) error
	// RegisterAfterCommit 仅在提交成功后执行回调，注册失败时返回错误。
	RegisterAfterCommit(ctx context.Context, fn func(context.Context)) error
}

// TxManager 供只需要嵌套事务和简单提交回调的调用方使用。
type TxManager interface {
	// InTx 开启或复用同一 DB 实例的本地事务。
	InTx(ctx context.Context, fn func(txCtx context.Context) error) error
	// AfterCommit 注册提交后回调；仅在最外层事务 Commit 成功后按序触发。
	AfterCommit(ctx context.Context, fn func(context.Context))
}

// DBProvider 定义数据访问层（Repo、Outbox、Inbox、参与方存储）统一获取句柄的受控接口。
type DBProvider interface {
	// DB 返回与当前 context 绑定的 *gorm.DB。
	// 若 ctx 不含事务则返回默认 DB；若 ctx 携带错误 DB 或已失效事务则返回错误，严禁静默退回默认连接。
	DB(ctx context.Context) (*gorm.DB, error)
	// TxDB 要求 ctx 必须携带属于本 DB 的活跃事务，返回对应的事务 *gorm.DB。
	TxDB(ctx context.Context) (*gorm.DB, error)
}

// SavePointManage 定义事件库与事务 SDK 共用的完整本地事务与受控保存点能力。
type SavePointManage interface {
	TxManager
	DBProvider
	// InRootTx 要求 ctx 中不存在活跃、跨库或过期事务，强制建立新的根物理事务。
	InRootTx(ctx context.Context, fn func(txCtx context.Context) error) error
	// InSavePoint 在活跃事务内建立受控保存点，用于局部业务回滚并在父事务落盘确定性拒绝结果。
	InSavePoint(ctx context.Context, fn func(scopeCtx context.Context) error) error
	// MarkRollbackOnly 将当前活跃同库事务标记为 rollback-only。
	MarkRollbackOnly(ctx context.Context, reason error) error
	// RegisterAfterCommit 注册提交后回调，在无事务、跨库或过期时返回明确错误。
	RegisterAfterCommit(ctx context.Context, fn func(context.Context)) error
	// IsActiveTx 返回 ctx 当前是否处于本 Manager 绑定 DB 的活跃事务中。
	IsActiveTx(ctx context.Context) bool
}

// AfterCommitPanicHandler 用于接管 AfterCommit 钩子 panic 的日志/指标上报。
type AfterCommitPanicHandler func(ctx context.Context, recovered any, stack []byte)

// AfterCommitRejectHandler 用于观测 AfterCommit 注册被拒绝（无事务、错库或事务已过期）的情况。
type AfterCommitRejectHandler func(ctx context.Context, err error)

// Option 配置 Manager 的可选行为。
type Option func(*Manager)

// WithAfterCommitPanicHandler 配置 AfterCommit 钩子发生 panic 时的回调处理器。
// 即使自定义处理器自身发生 panic，也会被隔离，绝不会使已提交事务表现成失败。
func WithAfterCommitPanicHandler(handler AfterCommitPanicHandler) Option {
	return func(m *Manager) {
		m.onAfterCommitPanic = handler
	}
}

// WithAfterCommitRejectHandler 配置 AfterCommit 注册被拒绝时的观察回调。
func WithAfterCommitRejectHandler(handler AfterCommitRejectHandler) Option {
	return func(m *Manager) {
		m.onAfterCommitReject = handler
	}
}

// Manager 是绑定单一根 *gorm.DB 实例的本地事务管理器。
type Manager struct {
	// db 为构造时绑定的根 *gorm.DB 句柄（非活跃事务连接）。
	db *gorm.DB
	// identity 标识当前管理器所属底层连接池，用于阻止跨库误用活跃事务。
	identity dbIdentity
	// onAfterCommitPanic 为提交后回调触发 panic 时的可观测钩子。
	onAfterCommitPanic AfterCommitPanicHandler
	// onAfterCommitReject 为 AfterCommit 注册被拒绝时的可观测钩子。
	onAfterCommitReject AfterCommitRejectHandler
}

var (
	_ Transaction     = (*Manager)(nil)
	_ TxManager       = (*Manager)(nil)
	_ DBProvider      = (*Manager)(nil)
	_ SavePointManage = (*Manager)(nil)
)

// NewManager 为指定的根 *gorm.DB 创建事务管理器。
// 传入的 db 必须非空且未处于活跃事务中。
func NewManager(db *gorm.DB, opts ...Option) (*Manager, error) {
	if db == nil {
		return nil, ErrNilDB
	}
	if isTransactionalDB(db) {
		return nil, ErrTxDBAsRoot
	}

	id := resolveDBIdentity(db)
	m := &Manager{
		db:       db,
		identity: id,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	return m, nil
}

// InTx 开启或复用绑定到本 Manager 同一 DB 实例的本地事务。
func (m *Manager) InTx(ctx context.Context, fn func(txCtx context.Context) error) error {
	return m.InTxWithOptions(ctx, nil, fn)
}

// InTxWithOptions 使用指定的 sql.TxOptions 开启或复用本地事务。
// 嵌套调用时若传入与外层事务冲突的 opts，将返回 ErrTxOptionsConflict 并将同库事务标记为 rollback-only。
func (m *Manager) InTxWithOptions(ctx context.Context, opts *sql.TxOptions, fn func(txCtx context.Context) error) error {
	if m == nil || m.db == nil {
		return ErrNilDB
	}
	if fn == nil {
		return ErrNilFunc
	}
	if ctx == nil {
		ctx = context.Background()
	}

	if uow := unitOfWorkFromContext(ctx); uow != nil {
		return m.runNestedTx(ctx, uow, opts, fn)
	}
	return m.runRootTx(ctx, opts, fn)
}

// InRootTx 要求 ctx 中不能携带活跃、跨库或已过期的事务，强制创建新的根物理事务。
// 适用于事件消费与事务参与方等必须独占提交边界的入口，防止在外部未提交事务中提前对外报告成功。
func (m *Manager) InRootTx(ctx context.Context, fn func(txCtx context.Context) error) error {
	return m.InRootTxWithOptions(ctx, nil, fn)
}

// InRootTxWithOptions 在确保无外部事务的前提下使用指定 sql.TxOptions 开启新的根物理事务。
func (m *Manager) InRootTxWithOptions(ctx context.Context, opts *sql.TxOptions, fn func(txCtx context.Context) error) error {
	if m == nil || m.db == nil {
		return ErrNilDB
	}
	if fn == nil {
		return ErrNilFunc
	}
	if ctx == nil {
		ctx = context.Background()
	}

	if uow := unitOfWorkFromContext(ctx); uow != nil {
		if !uow.id.equal(m.identity) {
			return ErrDBMismatch
		}
		if uow.isActiveFor(m.identity) {
			return ErrExternalTxActive
		}
		return ErrTxExpired
	}
	return m.runRootTx(ctx, opts, fn)
}

// DB 返回与 ctx 绑定的 *gorm.DB。
// 当 ctx 无事务时返回本 Manager 绑定的默认 *gorm.DB；
// 当 ctx 携带事务但属于其他 DB 或已失效时，直接报错，严禁静默退回非事务连接。
func (m *Manager) DB(ctx context.Context) (*gorm.DB, error) {
	if m == nil || m.db == nil {
		return nil, ErrNilDB
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if uow := unitOfWorkFromContext(ctx); uow != nil {
		tx, err := uow.resolveTx(m.identity)
		if err != nil {
			return nil, err
		}
		return tx.WithContext(ctx), nil
	}
	return m.db.WithContext(ctx), nil
}

// TxDB 要求 ctx 必须携带属于本 Manager 同一 DB 实例的活跃事务，并返回对应的 *gorm.DB。
// 适用于写路径、Outbox、Inbox 等禁止退回非事务连接的调用方。
func (m *Manager) TxDB(ctx context.Context) (*gorm.DB, error) {
	if m == nil || m.db == nil {
		return nil, ErrNilDB
	}
	if ctx == nil {
		return nil, ErrNoActiveTx
	}
	uow := unitOfWorkFromContext(ctx)
	if uow == nil {
		return nil, ErrNoActiveTx
	}
	tx, err := uow.resolveTx(m.identity)
	if err != nil {
		return nil, err
	}
	return tx.WithContext(ctx), nil
}

// IsActiveTx 返回 ctx 当前是否处于本 Manager 绑定 DB 的活跃事务中。
func (m *Manager) IsActiveTx(ctx context.Context) bool {
	if m == nil || m.db == nil {
		return false
	}
	uow := unitOfWorkFromContext(ctx)
	if uow == nil {
		return false
	}
	return uow.isActiveFor(m.identity)
}

// MarkRollbackOnly 显式将当前活跃的同库事务标记为 rollback-only。
// 标记后即使最外层回调返回 nil，提交也会被强制拒绝并回滚。
func (m *Manager) MarkRollbackOnly(ctx context.Context, reason error) error {
	if m == nil || m.db == nil {
		return ErrNilDB
	}
	uow := unitOfWorkFromContext(ctx)
	if uow == nil {
		return ErrNoActiveTx
	}
	return uow.markRollbackOnly(m.identity, reason)
}

// AfterCommit 注册提交后回调；仅在最外层事务 Commit 成功后按注册顺序执行。
// 若 ctx 无活跃事务、属于其他 DB 或事务已结束，则拒绝注册且绝不执行回调。
func (m *Manager) AfterCommit(ctx context.Context, fn func(context.Context)) {
	if err := m.RegisterAfterCommit(ctx, fn); err != nil {
		m.reportAfterCommitReject(ctx, err)
	}
}

// RegisterAfterCommit 注册提交后回调，并在无活跃事务、跨库或事务已过期时返回明确错误。
func (m *Manager) RegisterAfterCommit(ctx context.Context, fn func(context.Context)) error {
	if m == nil || m.db == nil {
		return ErrNilDB
	}
	if fn == nil {
		return nil
	}
	uow := unitOfWorkFromContext(ctx)
	if uow == nil {
		return ErrNoActiveTx
	}
	return uow.addAfterCommit(m.identity, fn)
}

func (m *Manager) runRootTx(ctx context.Context, opts *sql.TxOptions, fn func(txCtx context.Context) error) error {
	var beginOpts []*sql.TxOptions
	if opts != nil {
		copied := *opts
		beginOpts = []*sql.TxOptions{&copied}
	}

	gormTx := m.db.WithContext(ctx).Begin(beginOpts...)
	if gormTx.Error != nil {
		return gormTx.Error
	}

	uow := newUnitOfWork(m.identity, gormTx, opts)
	txCtx := context.WithValue(ctx, txContextKey{}, uow)

	committed := false
	panicked := true
	var hooks []func(context.Context)

	defer func() {
		if panicked {
			// 回调发生 panic 或 runtime.Goexit：先废止 UoW，再回滚，不触发任何 AfterCommit，也不吞掉原始 panic。
			tx, _, _, _ := uow.finish()
			if tx != nil {
				_ = tx.Rollback().Error
			}
			return
		}
		if committed && len(hooks) > 0 {
			// 传入去除取消信号的外层 ctx：保留 Trace/Metadata，不含已废止 UoW，且不受请求结束瞬时取消影响。
			m.runAfterCommitHooks(context.WithoutCancel(ctx), hooks)
		}
	}()

	fnErr := fn(txCtx)
	panicked = false

	// 回调返回后立即废止 UoW，禁止泄露到后台协程的 txCtx 在提交阶段或结束后复用。
	tx, rollbackOnly, rollbackReason, registeredHooks := uow.finish()

	if fnErr != nil {
		if rbErr := tx.Rollback().Error; rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			return errors.Join(fnErr, fmt.Errorf("gormx/tx: rollback failed: %w", rbErr))
		}
		return fnErr
	}

	if rollbackOnly {
		rbErr := tx.Rollback().Error
		baseErr := ErrRollbackOnly
		if rollbackReason != nil {
			baseErr = fmt.Errorf("%w: %w", ErrRollbackOnly, rollbackReason)
		}
		if rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			return errors.Join(baseErr, fmt.Errorf("gormx/tx: rollback failed: %w", rbErr))
		}
		return baseErr
	}

	if commitErr := tx.Commit().Error; commitErr != nil {
		// Commit 返回错误时数据库侧状态未明，保留原始错误并标记 ErrCommitUncertain，绝不触发 AfterCommit。
		return fmt.Errorf("%w: %w", ErrCommitUncertain, commitErr)
	}

	committed = true
	hooks = registeredHooks
	return nil
}

func (m *Manager) runNestedTx(ctx context.Context, uow *unitOfWork, opts *sql.TxOptions, fn func(txCtx context.Context) error) error {
	if err := uow.validateNested(m.identity, opts); err != nil {
		return err
	}

	completed := false
	defer func() {
		if !completed {
			// 内层回调发生 panic（或 Goexit），即便外层 recover 吞掉也必须拒绝提交。
			_ = uow.markRollbackOnly(m.identity, ErrTxPanicked)
		}
	}()

	err := fn(ctx)
	completed = true
	if err != nil {
		_ = uow.markRollbackOnly(m.identity, err)
		return err
	}
	return nil
}

func (m *Manager) runAfterCommitHooks(ctx context.Context, hooks []func(context.Context)) {
	for _, hook := range hooks {
		if hook == nil {
			continue
		}
		m.runSingleAfterCommitHook(ctx, hook)
	}
}

func (m *Manager) runSingleAfterCommitHook(ctx context.Context, hook func(context.Context)) {
	defer func() {
		if recovered := recover(); recovered != nil {
			m.reportAfterCommitPanic(ctx, recovered, debug.Stack())
		}
	}()
	hook(ctx)
}

func (m *Manager) reportAfterCommitPanic(ctx context.Context, recovered any, stack []byte) {
	defer func() {
		// 即使 panic 上报器自身异常，也不得传播导致已提交事务表现成失败。
		_ = recover()
	}()
	if m.onAfterCommitPanic != nil {
		m.onAfterCommitPanic(ctx, recovered, stack)
		return
	}
	slog.Default().ErrorContext(ctx, "gormx/tx: after-commit hook panicked",
		"panic", recovered,
		"stack", string(stack),
	)
}

func (m *Manager) reportAfterCommitReject(ctx context.Context, err error) {
	defer func() {
		_ = recover()
	}()
	if ctx == nil {
		ctx = context.Background()
	}
	if m.onAfterCommitReject != nil {
		m.onAfterCommitReject(ctx, err)
		return
	}
	slog.Default().WarnContext(ctx, "gormx/tx: after-commit hook rejected", "error", err)
}

func isTransactionalDB(db *gorm.DB) bool {
	if db == nil {
		return false
	}
	if db.Statement != nil && db.Statement.ConnPool != nil {
		if _, ok := db.Statement.ConnPool.(gorm.TxCommitter); ok {
			return true
		}
	}
	if db.Config != nil && db.Config.ConnPool != nil {
		if _, ok := db.Config.ConnPool.(gorm.TxCommitter); ok {
			return true
		}
	}
	return false
}

func resolveDBIdentity(db *gorm.DB) dbIdentity {
	if sqlDB, err := db.DB(); err == nil && sqlDB != nil {
		return dbIdentity{sqlDB: sqlDB}
	}
	return dbIdentity{fallback: &dbIdentityToken{}}
}
