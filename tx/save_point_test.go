package tx_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/fireflycore/gormx/tx"
)

func TestSavePointIsolatesHooksAndNestedRollbackOnly(t *testing.T) {
	db, state := openStubGormDB(t)
	mgr, err := tx.NewManager(db)
	if err != nil {
		t.Fatal(err)
	}
	rejected := errors.New("business rejected")
	var ran []string
	var expired context.Context
	err = mgr.InTx(context.Background(), func(outer context.Context) error {
		mgr.AfterCommit(outer, func(context.Context) { ran = append(ran, "outer-before") })
		if err := mgr.InSavePoint(outer, func(child context.Context) error {
			expired = child
			mgr.AfterCommit(child, func(context.Context) { ran = append(ran, "discarded") })
			// 既有嵌套业务方法失败，即使吞掉错误也必须回滚整个子作用域。
			_ = mgr.InTx(child, func(context.Context) error { return rejected })
			return nil
		}); !errors.Is(err, tx.ErrRollbackOnly) || !errors.Is(err, rejected) {
			t.Fatalf("expected child rollback-only: %v", err)
		}
		if _, err := mgr.TxDB(expired); !errors.Is(err, tx.ErrTxExpired) {
			t.Fatalf("child context must expire before outer commit: %v", err)
		}
		if err := mgr.RegisterAfterCommit(expired, func(context.Context) {}); !errors.Is(err, tx.ErrTxExpired) {
			t.Fatalf("expired child accepted hook: %v", err)
		}
		if err := mgr.InSavePoint(outer, func(child context.Context) error {
			mgr.AfterCommit(child, func(context.Context) { ran = append(ran, "child-success") })
			return mgr.InTx(child, func(inner context.Context) error {
				mgr.AfterCommit(inner, func(context.Context) { ran = append(ran, "nested-success") })
				return nil
			})
		}); err != nil {
			return err
		}
		mgr.AfterCommit(outer, func(context.Context) { ran = append(ran, "outer-after") })
		if len(ran) != 0 {
			t.Fatalf("hooks ran before root commit: %v", ran)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"outer-before", "child-success", "nested-success", "outer-after"}; !reflect.DeepEqual(ran, want) {
		t.Fatalf("hooks got %v, want %v", ran, want)
	}
	if begins, commits, rollbacks, _ := state.snapshot(); begins != 1 || commits != 1 || rollbacks != 0 {
		t.Fatalf("savepoints must share one physical transaction: %d %d %d", begins, commits, rollbacks)
	}
}

func TestSavePointNeverClearsParentRollbackOnly(t *testing.T) {
	db, _ := openStubGormDB(t)
	mgr, _ := tx.NewManager(db)
	reason := errors.New("parent failure")
	hookRan := false
	err := mgr.InTx(context.Background(), func(outer context.Context) error {
		if err := mgr.MarkRollbackOnly(outer, reason); err != nil {
			return err
		}
		_ = mgr.InSavePoint(outer, func(context.Context) error { return errors.New("child failure") })
		return mgr.InSavePoint(outer, func(child context.Context) error {
			mgr.AfterCommit(child, func(context.Context) { hookRan = true })
			return nil
		})
	})
	if !errors.Is(err, tx.ErrRollbackOnly) || !errors.Is(err, reason) || hookRan {
		t.Fatalf("parent rollback-only lost: err=%v hook=%v", err, hookRan)
	}
}

func TestNestedSavePointDiscardsPromotedChildHooksOnRollback(t *testing.T) {
	db, _ := openStubGormDB(t)
	mgr, _ := tx.NewManager(db)
	hookRan := false
	err := mgr.InTx(context.Background(), func(outer context.Context) error {
		_ = mgr.InSavePoint(outer, func(child context.Context) error {
			if err := mgr.InSavePoint(child, func(grandchild context.Context) error {
				mgr.AfterCommit(grandchild, func(context.Context) { hookRan = true })
				return nil
			}); err != nil {
				return err
			}
			return errors.New("discard both scopes")
		})
		return nil
	})
	if err != nil || hookRan {
		t.Fatalf("rolled-back descendant hook leaked: err=%v hook=%v", err, hookRan)
	}
}

func TestSavePointInfrastructureErrorsAndPanicPreventParentCommit(t *testing.T) {
	for _, phase := range []string{"begin", "rollback", "release", "panic"} {
		t.Run(phase, func(t *testing.T) {
			db, state := openStubGormDB(t)
			mgr, _ := tx.NewManager(db)
			failure := errors.New("savepoint failure")
			err := mgr.InTx(context.Background(), func(outer context.Context) error {
				if phase == "begin" {
					state.nextExecErr = failure
				}
				func() {
					defer func() { _ = recover() }()
					_ = mgr.InSavePoint(outer, func(context.Context) error {
						if phase == "panic" {
							panic("crash")
						}
						state.nextExecErr = failure
						if phase == "rollback" {
							return errors.New("business failure")
						}
						return nil
					})
				}()
				return nil // 吞掉错误/panic 仍不得提交。
			})
			if !errors.Is(err, tx.ErrRollbackOnly) {
				t.Fatalf("expected parent rollback-only: %v", err)
			}
			if _, commits, rollbacks, _ := state.snapshot(); commits != 0 || rollbacks != 1 {
				t.Fatalf("parent committed after savepoint failure: %d %d", commits, rollbacks)
			}
		})
	}
}

func TestSavePointRejectsMissingForeignAndExpiredContexts(t *testing.T) {
	db, _ := openStubGormDB(t)
	otherDB, _ := openStubGormDB(t)
	mgr, _ := tx.NewManager(db)
	other, _ := tx.NewManager(otherDB)
	fn := func(context.Context) error { t.Fatal("invalid scope callback executed"); return nil }
	if err := mgr.InSavePoint(context.Background(), fn); !errors.Is(err, tx.ErrNoActiveTx) {
		t.Fatal(err)
	}
	var expired context.Context
	if err := mgr.InTx(context.Background(), func(ctx context.Context) error {
		expired = ctx
		if err := other.InSavePoint(ctx, fn); !errors.Is(err, tx.ErrDBMismatch) {
			t.Fatal(err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := mgr.InSavePoint(expired, fn); !errors.Is(err, tx.ErrTxExpired) {
		t.Fatal(err)
	}
}
