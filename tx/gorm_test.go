package tx_test

import (
	"context"
	"errors"
	"testing"

	"github.com/fireflycore/gormx/tx"
	"gorm.io/gorm"
)

func TestRepositoryTransaction(t *testing.T) {
	db, state := openStubGormDB(t)
	manager, err := tx.NewManager(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Transaction(t.Context(), func(db *gorm.DB) error {
		return db.Exec("SELECT 1").Error
	}); err != nil {
		t.Fatal(err)
	}
	cause := errors.New("reject write")
	err = manager.InTx(t.Context(), func(ctx context.Context) error {
		err := manager.Transaction(ctx, func(db *gorm.DB) error {
			if db.Statement.ConnPool != manager.WithContext(ctx).Statement.ConnPool {
				t.Fatal("repository did not reuse caller transaction")
			}
			return cause
		})
		if err != cause {
			t.Fatalf("nested error = %v", err)
		}
		return nil
	})
	if !errors.Is(err, tx.ErrRollbackOnly) || !errors.Is(err, cause) {
		t.Fatalf("root error = %v", err)
	}
	begins, commits, rollbacks, queries := state.snapshot()
	if begins != 2 || commits != 1 || rollbacks != 1 || len(queries) != 1 {
		t.Fatalf("begins=%d commits=%d rollbacks=%d queries=%v", begins, commits, rollbacks, queries)
	}
}

func TestInvalidRepositoryContext(t *testing.T) {
	db, state := openStubGormDB(t)
	manager, err := tx.NewManager(db)
	if err != nil {
		t.Fatal(err)
	}
	other, otherState := openStubGormDB(t)
	foreign, err := tx.NewManager(other)
	if err != nil {
		t.Fatal(err)
	}
	check := func(m *tx.Manager, ctx context.Context, want error) {
		t.Helper()
		session := m.WithContext(ctx)
		if session.Statement.ConnPool != nil || session.Config.ConnPool != nil {
			t.Fatal("invalid session retained a connection")
		}
		type item struct{ ID int }
		for _, got := range []error{
			session.Take(&item{}).Error,
			session.Raw("SELECT 1").Scan(&item{}).Error,
			session.Create(&item{ID: 1}).Error,
			session.Exec("DELETE FROM items").Error,
			m.Transaction(ctx, func(*gorm.DB) error { t.Fatal("unexpected transaction"); return nil }),
		} {
			if !errors.Is(got, want) {
				t.Errorf("got %v, want %v", got, want)
			}
		}
	}
	var expired context.Context
	err = manager.InTx(t.Context(), func(ctx context.Context) error {
		expired = ctx
		check(foreign, ctx, tx.ErrDBMismatch)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	check(manager, expired, tx.ErrTxExpired)
	for _, s := range []*stubDBState{state, otherState} {
		_, _, _, queries := s.snapshot()
		if len(queries) != 0 {
			t.Fatalf("unexpected SQL %v", queries)
		}
	}
	if err := manager.WithContext(t.Context()).Exec("SELECT 1").Error; err != nil {
		t.Fatal(err)
	}
}
