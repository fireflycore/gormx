package tx_test

import (
	"context"
	"database/sql"
	"errors"
	"runtime"
	"testing"

	"github.com/fireflycore/gormx/tx"
)

func TestInRootTxBoundaryEnforcement(t *testing.T) {
	dbA, stateA := openStubGormDB(t)
	dbB, _ := openStubGormDB(t)
	mgrA, err := tx.NewManager(dbA)
	if err != nil {
		t.Fatal(err)
	}
	mgrB, err := tx.NewManager(dbB)
	if err != nil {
		t.Fatal(err)
	}

	// 无外部事务时可正常建立根事务并提交。
	hookRan := false
	if err := mgrA.InRootTx(context.Background(), func(txCtx context.Context) error {
		if !mgrA.IsActiveTx(txCtx) {
			t.Fatal("expected active tx inside InRootTx")
		}
		// 业务内部嵌套普通 InTx 仍正常复用同一根事务。
		return mgrA.InTx(txCtx, func(inner context.Context) error {
			mgrA.AfterCommit(inner, func(context.Context) { hookRan = true })
			_, err := mgrA.TxDB(inner)
			return err
		})
	}); err != nil {
		t.Fatalf("InRootTx failed: %v", err)
	}
	if !hookRan {
		t.Fatal("expected AfterCommit hook to run after InRootTx commit")
	}

	// 在活跃根事务中调用 InRootTx 必须返回 ErrExternalTxActive；跨库返回 ErrDBMismatch；过期返回 ErrTxExpired。
	var expired context.Context
	err = mgrA.InTx(context.Background(), func(outer context.Context) error {
		expired = outer
		if err := mgrA.InRootTx(outer, func(context.Context) error {
			t.Fatal("InRootTx callback must not execute inside external active tx")
			return nil
		}); !errors.Is(err, tx.ErrExternalTxActive) {
			t.Fatalf("expected ErrExternalTxActive, got %v", err)
		}
		if err := mgrB.InRootTx(outer, func(context.Context) error {
			t.Fatal("cross-db InRootTx callback must not execute")
			return nil
		}); !errors.Is(err, tx.ErrDBMismatch) {
			t.Fatalf("expected ErrDBMismatch, got %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("outer tx failed: %v", err)
	}
	if err := mgrA.InRootTx(expired, func(context.Context) error {
		t.Fatal("expired InRootTx callback must not execute")
		return nil
	}); !errors.Is(err, tx.ErrTxExpired) {
		t.Fatalf("expected ErrTxExpired, got %v", err)
	}

	begins, commits, rollbacks, _ := stateA.snapshot()
	if begins != 2 || commits != 2 || rollbacks != 0 {
		t.Fatalf("unexpected tx counts: begins=%d commits=%d rollbacks=%d", begins, commits, rollbacks)
	}
}

func TestCommitUncertainSemantics(t *testing.T) {
	db, state := openStubGormDB(t)
	networkDrop := errors.New("connection reset during commit")
	state.commitErr = networkDrop
	mgr, err := tx.NewManager(db)
	if err != nil {
		t.Fatal(err)
	}

	hookRan := false
	err = mgr.InRootTx(context.Background(), func(txCtx context.Context) error {
		mgr.AfterCommit(txCtx, func(context.Context) { hookRan = true })
		return nil
	})
	if !tx.IsCommitUncertain(err) || !errors.Is(err, tx.ErrCommitUncertain) || !errors.Is(err, networkDrop) {
		t.Fatalf("expected ErrCommitUncertain wrapping networkDrop, got %v", err)
	}
	if hookRan {
		t.Fatal("AfterCommit must not fire when commit outcome is uncertain")
	}
}

func TestGoexitRollsBackAndExpiresContext(t *testing.T) {
	t.Run("root Goexit", func(t *testing.T) {
		db, state := openStubGormDB(t)
		mgr, err := tx.NewManager(db)
		if err != nil {
			t.Fatal(err)
		}

		var leaked context.Context
		hookRan := false
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = mgr.InTx(context.Background(), func(txCtx context.Context) error {
				leaked = txCtx
				mgr.AfterCommit(txCtx, func(context.Context) { hookRan = true })
				runtime.Goexit()
				return nil
			})
		}()
		<-done

		if hookRan {
			t.Fatal("AfterCommit must not run on runtime.Goexit")
		}
		if _, err := mgr.TxDB(leaked); !errors.Is(err, tx.ErrTxExpired) {
			t.Fatalf("expected expired tx context after Goexit, got %v", err)
		}
		begins, commits, rollbacks, _ := state.snapshot()
		if begins != 1 || commits != 0 || rollbacks != 1 {
			t.Fatalf("expected rollback on Goexit: begins=%d commits=%d rollbacks=%d", begins, commits, rollbacks)
		}
	})

	t.Run("savepoint Goexit", func(t *testing.T) {
		db, state := openStubGormDB(t)
		mgr, err := tx.NewManager(db)
		if err != nil {
			t.Fatal(err)
		}

		var childCtx context.Context
		hookRan := false
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = mgr.InTx(context.Background(), func(outer context.Context) error {
				mgr.AfterCommit(outer, func(context.Context) { hookRan = true })
				return mgr.InSavePoint(outer, func(child context.Context) error {
					childCtx = child
					mgr.AfterCommit(child, func(context.Context) { hookRan = true })
					runtime.Goexit()
					return nil
				})
			})
		}()
		<-done

		if hookRan {
			t.Fatal("AfterCommit must not run on savepoint Goexit")
		}
		if _, err := mgr.TxDB(childCtx); !errors.Is(err, tx.ErrTxExpired) {
			t.Fatalf("expected expired child context after Goexit, got %v", err)
		}
		begins, commits, rollbacks, _ := state.snapshot()
		if begins != 1 || commits != 0 || rollbacks != 1 {
			t.Fatalf("expected outer rollback on savepoint Goexit: begins=%d commits=%d rollbacks=%d", begins, commits, rollbacks)
		}
	})
}

func TestMatchingNestedTxOptionsAndRejectHandlerPanicIsolation(t *testing.T) {
	db, state := openStubGormDB(t)
	rejectCalls := 0
	mgr, err := tx.NewManager(db, tx.WithAfterCommitRejectHandler(func(context.Context, error) {
		rejectCalls++
		panic("reject observer boom")
	}))
	if err != nil {
		t.Fatal(err)
	}

	// RejectHandler 自身 panic 必须被隔离。
	mgr.AfterCommit(context.Background(), func(context.Context) {})
	if rejectCalls != 1 {
		t.Fatalf("expected 1 reject call, got %d", rejectCalls)
	}

	opts := &sql.TxOptions{
		Isolation: sql.LevelRepeatableRead,
		ReadOnly:  false,
	}
	err = mgr.InTxWithOptions(context.Background(), opts, func(outer context.Context) error {
		return mgr.InTxWithOptions(outer, &sql.TxOptions{
			Isolation: sql.LevelRepeatableRead,
			ReadOnly:  false,
		}, func(inner context.Context) error {
			handle, err := mgr.TxDB(inner)
			if err != nil {
				return err
			}
			return handle.Exec("INSERT INTO items VALUES (1)").Error
		})
	})
	if err != nil {
		t.Fatalf("matching nested TxOptions should succeed, got %v", err)
	}
	begins, commits, rollbacks, _ := state.snapshot()
	if begins != 1 || commits != 1 || rollbacks != 0 {
		t.Fatalf("expected 1 commit, got begins=%d commits=%d rollbacks=%d", begins, commits, rollbacks)
	}
}
