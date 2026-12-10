package tx_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"

	"github.com/fireflycore/gormx/tx"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// ExampleManager_contract 展示 gormx/tx 的四种核心本地事务用法：
// 1. 原子写入与提交后非阻塞唤醒；
// 2. 嵌套失败即使外层吞错仍强制整体回滚；
// 3. 保存点回滚局部业务和钩子后，在父事务落盘确定性拒绝结果。
func ExampleManager_contract() {
	state := &stubDBState{}
	sqlDB := sql.OpenDB(&exampleConnector{state: state})
	defer func() { _ = sqlDB.Close() }()

	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{
		DisableAutomaticPing: true,
		Logger:               gormlogger.Discard,
	})
	if err != nil {
		panic(err)
	}

	mgr, err := tx.NewManager(db)
	if err != nil {
		panic(err)
	}

	wakeup := make(chan struct{}, 1)

	// 1) 原子写入 + 提交后非阻塞唤醒。
	err = mgr.InRootTx(context.Background(), func(txCtx context.Context) error {
		handle, err := mgr.TxDB(txCtx)
		if err != nil {
			return err
		}
		if err := handle.Exec("INSERT INTO records(id, state) VALUES ('r1', 'accepted')").Error; err != nil {
			return err
		}
		mgr.AfterCommit(txCtx, func(context.Context) {
			select {
			case wakeup <- struct{}{}:
			default:
			}
		})
		return nil
	})
	fmt.Println("atomic:", err == nil, "notified:", len(wakeup) == 1)

	// 2) 嵌套失败被吞仍整体回滚。
	err = mgr.InTx(context.Background(), func(outer context.Context) error {
		_ = mgr.InTx(outer, func(inner context.Context) error {
			return errors.New("nested failure")
		})
		return nil
	})
	fmt.Println("nested-rollback-only:", errors.Is(err, tx.ErrRollbackOnly))

	// 3) 保存点回滚局部业务与钩子，父事务继续记录拒绝结果并提交。
	discardedHookRan := false
	parentHookRan := false
	bizRejected := errors.New("quota exceeded")
	err = mgr.InRootTx(context.Background(), func(root context.Context) error {
		savePointErr := mgr.InSavePoint(root, func(child context.Context) error {
			handle, err := mgr.TxDB(child)
			if err != nil {
				return err
			}
			if err := handle.Exec("INSERT INTO records(id, state) VALUES ('r2', 'tentative')").Error; err != nil {
				return err
			}
			mgr.AfterCommit(child, func(context.Context) { discardedHookRan = true })
			return bizRejected
		})
		if errors.Is(savePointErr, bizRejected) {
			handle, err := mgr.TxDB(root)
			if err != nil {
				return err
			}
			if err := handle.Exec("INSERT INTO rejection_log(id, reason) VALUES ('r2', 'quota exceeded')").Error; err != nil {
				return err
			}
			mgr.AfterCommit(root, func(context.Context) { parentHookRan = true })
			return nil
		}
		return savePointErr
	})
	fmt.Println("savepoint-rejection-recorded:", err == nil, "discarded-hook:", discardedHookRan, "parent-hook:", parentHookRan)

	// Output:
	// atomic: true notified: true
	// nested-rollback-only: true
	// savepoint-rejection-recorded: true discarded-hook: false parent-hook: true
}

type exampleConnector struct{ state *stubDBState }

func (c *exampleConnector) Connect(context.Context) (driver.Conn, error) {
	return &stubConn{state: c.state}, nil
}

func (c *exampleConnector) Driver() driver.Driver { return stubDriver{} }
