package tx_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/fireflycore/gormx/tx"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

type stubDBState struct {
	mu           sync.Mutex
	beginCount   int
	commitCount  int
	rollbackCnt  int
	execQueries  []string
	beginErr     error
	commitErr    error
	rollbackErr  error
	nextExecErr  error
	activeTxRefs int
}

func (s *stubDBState) snapshot() (begins, commits, rollbacks int, queries []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	copied := make([]string, len(s.execQueries))
	copy(copied, s.execQueries)
	return s.beginCount, s.commitCount, s.rollbackCnt, copied
}

type stubConnector struct {
	state *stubDBState
}

func (c *stubConnector) Connect(context.Context) (driver.Conn, error) {
	return &stubConn{state: c.state}, nil
}

func (c *stubConnector) Driver() driver.Driver {
	return stubDriver{}
}

type stubDriver struct{}

func (stubDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("stub driver requires sql.OpenDB")
}

type stubConn struct {
	state *stubDBState
}

func (c *stubConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare not used in stub")
}

func (c *stubConn) Close() error { return nil }

func (c *stubConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *stubConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	if c.state.beginErr != nil {
		return nil, c.state.beginErr
	}
	c.state.beginCount++
	c.state.activeTxRefs++
	return &stubTx{state: c.state}, nil
}

func (c *stubConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.state.mu.Lock()
	defer c.state.mu.Unlock()
	c.state.execQueries = append(c.state.execQueries, query)
	if c.state.nextExecErr != nil {
		err := c.state.nextExecErr
		c.state.nextExecErr = nil
		return nil, err
	}
	return driver.RowsAffected(1), nil
}

func (c *stubConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	c.state.mu.Lock()
	c.state.execQueries = append(c.state.execQueries, query)
	c.state.mu.Unlock()
	return &stubEmptyRows{}, nil
}

func (c *stubConn) Ping(context.Context) error { return nil }

type stubTx struct {
	state *stubDBState
	done  bool
}

func (t *stubTx) Commit() error {
	t.state.mu.Lock()
	defer t.state.mu.Unlock()
	if t.done {
		return sql.ErrTxDone
	}
	t.done = true
	t.state.activeTxRefs--
	if t.state.commitErr != nil {
		return t.state.commitErr
	}
	t.state.commitCount++
	return nil
}

func (t *stubTx) Rollback() error {
	t.state.mu.Lock()
	defer t.state.mu.Unlock()
	if t.done {
		return sql.ErrTxDone
	}
	t.done = true
	t.state.activeTxRefs--
	t.state.rollbackCnt++
	if t.state.rollbackErr != nil {
		return t.state.rollbackErr
	}
	return nil
}

type stubEmptyRows struct{}

func (r *stubEmptyRows) Columns() []string { return []string{"ok"} }
func (r *stubEmptyRows) Close() error      { return nil }
func (r *stubEmptyRows) Next([]driver.Value) error {
	return io.EOF
}

func openStubGormDB(t *testing.T, opts ...func(*gorm.Config)) (*gorm.DB, *stubDBState) {
	t.Helper()
	state := &stubDBState{}
	sqlDB := sql.OpenDB(&stubConnector{state: state})
	t.Cleanup(func() { _ = sqlDB.Close() })

	cfg := &gorm.Config{
		DisableAutomaticPing: true,
		Logger:               gormlogger.Discard,
	}
	for _, opt := range opts {
		opt(cfg)
	}
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), cfg)
	if err != nil {
		t.Fatalf("open stub gorm db: %v", err)
	}
	return db, state
}

type ctxValKey string

func TestNewManagerValidation(t *testing.T) {
	if _, err := tx.NewManager(nil); !errors.Is(err, tx.ErrNilDB) {
		t.Fatalf("expected ErrNilDB, got %v", err)
	}

	db, _ := openStubGormDB(t)
	activeTx := db.Begin()
	if activeTx.Error != nil {
		t.Fatalf("begin tx: %v", activeTx.Error)
	}
	t.Cleanup(func() { _ = activeTx.Rollback().Error })

	if _, err := tx.NewManager(activeTx); !errors.Is(err, tx.ErrTxDBAsRoot) {
		t.Fatalf("expected ErrTxDBAsRoot, got %v", err)
	}

	// 开启 PrepareStmt 的根 DB 不得误判为事务句柄。
	preparedDB, _ := openStubGormDB(t, func(cfg *gorm.Config) {
		cfg.PrepareStmt = true
	})
	if _, err := tx.NewManager(preparedDB); err != nil {
		t.Fatalf("expected PrepareStmt root db accepted, got %v", err)
	}

	mgr, err := tx.NewManager(db)
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	if err := mgr.InTx(context.Background(), nil); !errors.Is(err, tx.ErrNilFunc) {
		t.Fatalf("expected ErrNilFunc, got %v", err)
	}
}

func TestCommitAndAfterCommitOrder(t *testing.T) {
	db, state := openStubGormDB(t)
	mgr, err := tx.NewManager(db)
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}

	var events []string
	outerCtx := context.WithValue(context.Background(), ctxValKey("trace"), "trace-123")
	outerCtx, cancel := context.WithCancel(outerCtx)

	err = mgr.InTx(outerCtx, func(txCtx context.Context) error {
		if !mgr.InActiveTx(txCtx) {
			t.Fatal("expected InActiveTx=true inside transaction")
		}
		txDB, err := mgr.TxDB(txCtx)
		if err != nil {
			return err
		}
		if err := txDB.Exec("INSERT INTO items VALUES (1)").Error; err != nil {
			return err
		}
		mgr.AfterCommit(txCtx, func(hookCtx context.Context) {
			if got := hookCtx.Value(ctxValKey("trace")); got != "trace-123" {
				t.Errorf("expected outer ctx value preserved, got %v", got)
			}
			// 模拟外层请求在 Commit 成功、回调执行期间取消，后续回调的 hookCtx 不应被连带取消。
			cancel()
			if outerCtx.Err() == nil {
				t.Errorf("expected outerCtx canceled")
			}
			if hookCtx.Err() != nil {
				t.Errorf("expected hookCtx decoupled from cancel, got %v", hookCtx.Err())
			}
			events = append(events, "outer-1")
		})

		// 嵌套事务复用同一物理事务，内层返回时不触发 AfterCommit。
		if err := mgr.InTx(txCtx, func(innerCtx context.Context) error {
			innerDB, err := mgr.DB(innerCtx)
			if err != nil {
				return err
			}
			if err := innerDB.Exec("INSERT INTO items VALUES (2)").Error; err != nil {
				return err
			}
			mgr.AfterCommit(innerCtx, func(hookCtx context.Context) {
				if hookCtx.Err() != nil {
					t.Errorf("expected inner hookCtx decoupled from cancel, got %v", hookCtx.Err())
				}
				events = append(events, "inner-1")
			})
			return nil
		}); err != nil {
			return err
		}

		if len(events) != 0 {
			t.Fatalf("AfterCommit must not fire on inner return, got %v", events)
		}

		mgr.AfterCommit(txCtx, func(hookCtx context.Context) {
			if hookCtx.Err() != nil {
				t.Errorf("expected outer-2 hookCtx decoupled from cancel, got %v", hookCtx.Err())
			}
			events = append(events, "outer-2")
		})
		return nil
	})
	if err != nil {
		t.Fatalf("InTx commit failed: %v", err)
	}

	begins, commits, rollbacks, queries := state.snapshot()
	if begins != 1 || commits != 1 || rollbacks != 0 {
		t.Fatalf("unexpected tx counts: begins=%d commits=%d rollbacks=%d", begins, commits, rollbacks)
	}
	if len(queries) != 2 {
		t.Fatalf("expected 2 queries, got %v", queries)
	}
	want := []string{"outer-1", "inner-1", "outer-2"}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("unexpected AfterCommit order: got %v want %v", events, want)
	}
}

func TestErrorRollbackAndCommitFailure(t *testing.T) {
	t.Run("callback returns error", func(t *testing.T) {
		db, state := openStubGormDB(t)
		mgr, err := tx.NewManager(db)
		if err != nil {
			t.Fatalf("new manager: %v", err)
		}

		sentinel := errors.New("business failure")
		hookCalled := false
		err = mgr.InTx(context.Background(), func(txCtx context.Context) error {
			mgr.AfterCommit(txCtx, func(context.Context) { hookCalled = true })
			txDB, err := mgr.TxDB(txCtx)
			if err != nil {
				return err
			}
			_ = txDB.Exec("INSERT INTO items VALUES (1)").Error
			return sentinel
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("expected sentinel error, got %v", err)
		}
		if hookCalled {
			t.Fatal("AfterCommit must not run when transaction rolls back")
		}
		begins, commits, rollbacks, _ := state.snapshot()
		if begins != 1 || commits != 0 || rollbacks != 1 {
			t.Fatalf("unexpected tx counts: begins=%d commits=%d rollbacks=%d", begins, commits, rollbacks)
		}
	})

	t.Run("commit fails", func(t *testing.T) {
		db, state := openStubGormDB(t)
		commitErr := errors.New("serialization failure")
		state.commitErr = commitErr
		mgr, err := tx.NewManager(db)
		if err != nil {
			t.Fatalf("new manager: %v", err)
		}

		hookCalled := false
		err = mgr.InTx(context.Background(), func(txCtx context.Context) error {
			mgr.AfterCommit(txCtx, func(context.Context) { hookCalled = true })
			return nil
		})
		if !errors.Is(err, commitErr) {
			t.Fatalf("expected commit error, got %v", err)
		}
		if hookCalled {
			t.Fatal("AfterCommit must not run when Commit fails")
		}
	})

	t.Run("root panic rolls back and repanics", func(t *testing.T) {
		db, state := openStubGormDB(t)
		mgr, err := tx.NewManager(db)
		if err != nil {
			t.Fatalf("new manager: %v", err)
		}

		hookCalled := false
		var leakedCtx context.Context
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			_ = mgr.InTx(context.Background(), func(txCtx context.Context) error {
				leakedCtx = txCtx
				mgr.AfterCommit(txCtx, func(context.Context) { hookCalled = true })
				panic("unexpected crash")
			})
		}()

		if recovered != "unexpected crash" {
			t.Fatalf("expected original panic propagated, got %v", recovered)
		}
		if hookCalled {
			t.Fatal("AfterCommit must not run on panic")
		}
		begins, commits, rollbacks, _ := state.snapshot()
		if begins != 1 || commits != 0 || rollbacks != 1 {
			t.Fatalf("unexpected tx counts: begins=%d commits=%d rollbacks=%d", begins, commits, rollbacks)
		}
		if _, err := mgr.DB(leakedCtx); !errors.Is(err, tx.ErrTxExpired) {
			t.Fatalf("expected leaked ctx expired after panic, got %v", err)
		}
	})
}

func TestNestedRollbackOnlyWhenOuterSwallowsError(t *testing.T) {
	t.Run("swallowed inner error forces rollback", func(t *testing.T) {
		db, state := openStubGormDB(t)
		mgr, err := tx.NewManager(db)
		if err != nil {
			t.Fatalf("new manager: %v", err)
		}

		innerErr := errors.New("inner constraint error")
		hookCalled := false

		err = mgr.InTx(context.Background(), func(outerCtx context.Context) error {
			mgr.AfterCommit(outerCtx, func(context.Context) { hookCalled = true })

			_ = mgr.InTx(outerCtx, func(innerCtx context.Context) error {
				mgr.AfterCommit(innerCtx, func(context.Context) { hookCalled = true })
				return innerErr
			})
			// 外层吞掉内层错误并返回 nil。
			return nil
		})

		if !errors.Is(err, tx.ErrRollbackOnly) {
			t.Fatalf("expected ErrRollbackOnly, got %v", err)
		}
		if !errors.Is(err, innerErr) {
			t.Fatalf("expected original inner error wrapped, got %v", err)
		}
		if hookCalled {
			t.Fatal("AfterCommit must not fire when forced rollback-only")
		}
		begins, commits, rollbacks, _ := state.snapshot()
		if begins != 1 || commits != 0 || rollbacks != 1 {
			t.Fatalf("unexpected tx counts: begins=%d commits=%d rollbacks=%d", begins, commits, rollbacks)
		}
	})

	t.Run("deep nested L3 error swallowed by L2 and L1", func(t *testing.T) {
		db, state := openStubGormDB(t)
		mgr, err := tx.NewManager(db)
		if err != nil {
			t.Fatalf("new manager: %v", err)
		}

		l3Err := errors.New("level-3 failed")
		err = mgr.InTx(context.Background(), func(l1 context.Context) error {
			return mgr.InTx(l1, func(l2 context.Context) error {
				_ = mgr.InTx(l2, func(l3 context.Context) error {
					return l3Err
				})
				return nil
			})
		})
		if !errors.Is(err, tx.ErrRollbackOnly) || !errors.Is(err, l3Err) {
			t.Fatalf("expected ErrRollbackOnly wrapping l3Err, got %v", err)
		}
		_, commits, rollbacks, _ := state.snapshot()
		if commits != 0 || rollbacks != 1 {
			t.Fatalf("expected rollback only, commits=%d rollbacks=%d", commits, rollbacks)
		}
	})

	t.Run("swallowed inner panic forces rollback", func(t *testing.T) {
		db, state := openStubGormDB(t)
		mgr, err := tx.NewManager(db)
		if err != nil {
			t.Fatalf("new manager: %v", err)
		}

		hookCalled := false
		err = mgr.InTx(context.Background(), func(outerCtx context.Context) error {
			mgr.AfterCommit(outerCtx, func(context.Context) { hookCalled = true })
			func() {
				defer func() { _ = recover() }()
				_ = mgr.InTx(outerCtx, func(innerCtx context.Context) error {
					panic("inner panic")
				})
			}()
			return nil
		})

		if !errors.Is(err, tx.ErrRollbackOnly) || !errors.Is(err, tx.ErrTxPanicked) {
			t.Fatalf("expected ErrRollbackOnly + ErrTxPanicked, got %v", err)
		}
		if hookCalled {
			t.Fatal("AfterCommit must not fire after inner panic")
		}
		_, commits, rollbacks, _ := state.snapshot()
		if commits != 0 || rollbacks != 1 {
			t.Fatalf("expected rollback, commits=%d rollbacks=%d", commits, rollbacks)
		}
	})
}

func TestCrossDBMisuseRejected(t *testing.T) {
	dbA, stateA := openStubGormDB(t)
	dbB, stateB := openStubGormDB(t)

	var rejectedErrs []error
	mgrA, err := tx.NewManager(dbA)
	if err != nil {
		t.Fatalf("new manager A: %v", err)
	}
	mgrB, err := tx.NewManager(dbB, tx.WithAfterCommitRejectHandler(func(_ context.Context, err error) {
		rejectedErrs = append(rejectedErrs, err)
	}))
	if err != nil {
		t.Fatalf("new manager B: %v", err)
	}

	hookOnBExecuted := false
	err = mgrA.InTx(context.Background(), func(txCtxA context.Context) error {
		if mgrB.InActiveTx(txCtxA) {
			t.Fatal("mgrB must not consider mgrA tx active")
		}
		if _, err := mgrB.DB(txCtxA); !errors.Is(err, tx.ErrDBMismatch) {
			t.Fatalf("mgrB.DB expected ErrDBMismatch, got %v", err)
		}
		if _, err := mgrB.TxDB(txCtxA); !errors.Is(err, tx.ErrDBMismatch) {
			t.Fatalf("mgrB.TxDB expected ErrDBMismatch, got %v", err)
		}
		if err := mgrB.InTx(txCtxA, func(context.Context) error { return nil }); !errors.Is(err, tx.ErrDBMismatch) {
			t.Fatalf("mgrB.InTx expected ErrDBMismatch, got %v", err)
		}
		if err := mgrB.RegisterAfterCommit(txCtxA, func(context.Context) { hookOnBExecuted = true }); !errors.Is(err, tx.ErrDBMismatch) {
			t.Fatalf("mgrB.RegisterAfterCommit expected ErrDBMismatch, got %v", err)
		}
		// 经 TxManager.AfterCommit 跨库误注册也必须拒绝且不得混入 mgrA 的提交回调。
		mgrB.AfterCommit(txCtxA, func(context.Context) { hookOnBExecuted = true })
		if err := mgrB.MarkRollbackOnly(txCtxA, errors.New("cross")); !errors.Is(err, tx.ErrDBMismatch) {
			t.Fatalf("mgrB.MarkRollbackOnly expected ErrDBMismatch, got %v", err)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("mgrA.InTx failed: %v", err)
	}
	if hookOnBExecuted {
		t.Fatal("hook registered against wrong DB must never execute")
	}
	if len(rejectedErrs) != 1 || !errors.Is(rejectedErrs[0], tx.ErrDBMismatch) {
		t.Fatalf("expected 1 ErrDBMismatch reject report, got %v", rejectedErrs)
	}

	_, commitsA, _, _ := stateA.snapshot()
	beginsB, commitsB, rollbacksB, queriesB := stateB.snapshot()
	if commitsA != 1 {
		t.Fatalf("expected mgrA committed once, got %d", commitsA)
	}
	if beginsB != 0 || commitsB != 0 || rollbacksB != 0 || len(queriesB) != 0 {
		t.Fatalf("dbB must remain untouched, begins=%d commits=%d rollbacks=%d queries=%v", beginsB, commitsB, rollbacksB, queriesB)
	}
}

func TestExpiredTxContextRejected(t *testing.T) {
	db, state := openStubGormDB(t)
	var rejected []error
	mgr, err := tx.NewManager(db, tx.WithAfterCommitRejectHandler(func(_ context.Context, err error) {
		rejected = append(rejected, err)
	}))
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}

	var leakedCommitCtx context.Context
	var hookSawExpired bool
	err = mgr.InTx(context.Background(), func(txCtx context.Context) error {
		leakedCommitCtx = txCtx
		mgr.AfterCommit(txCtx, func(hookCtx context.Context) {
			// 钩子内闭包误用旧 txCtx 必须被拒绝；使用 hookCtx 可正常开启全新事务。
			if _, err := mgr.DB(txCtx); errors.Is(err, tx.ErrTxExpired) {
				hookSawExpired = true
			}
			if err := mgr.InTx(hookCtx, func(newTxCtx context.Context) error {
				_, err := mgr.TxDB(newTxCtx)
				return err
			}); err != nil {
				t.Errorf("starting new tx with hookCtx should succeed, got %v", err)
			}
		})
		return nil
	})
	if err != nil {
		t.Fatalf("commit tx failed: %v", err)
	}
	if !hookSawExpired {
		t.Fatal("expected leaked txCtx already expired when AfterCommit executes")
	}

	assertExpired := func(name string, expiredCtx context.Context) {
		t.Helper()
		if mgr.InActiveTx(expiredCtx) {
			t.Fatalf("%s: InActiveTx must be false", name)
		}
		if _, err := mgr.DB(expiredCtx); !errors.Is(err, tx.ErrTxExpired) {
			t.Fatalf("%s: DB expected ErrTxExpired, got %v", name, err)
		}
		if _, err := mgr.TxDB(expiredCtx); !errors.Is(err, tx.ErrTxExpired) {
			t.Fatalf("%s: TxDB expected ErrTxExpired, got %v", name, err)
		}
		if err := mgr.InTx(expiredCtx, func(context.Context) error { return nil }); !errors.Is(err, tx.ErrTxExpired) {
			t.Fatalf("%s: InTx expected ErrTxExpired, got %v", name, err)
		}
		if err := mgr.RegisterAfterCommit(expiredCtx, func(context.Context) {}); !errors.Is(err, tx.ErrTxExpired) {
			t.Fatalf("%s: RegisterAfterCommit expected ErrTxExpired, got %v", name, err)
		}
		hookRan := false
		mgr.AfterCommit(expiredCtx, func(context.Context) { hookRan = true })
		if hookRan {
			t.Fatalf("%s: AfterCommit on expired ctx must never execute", name)
		}
	}

	assertExpired("after commit", leakedCommitCtx)

	// 回滚后泄露的 txCtx 同样必须立即失效。
	var leakedRollbackCtx context.Context
	_ = mgr.InTx(context.Background(), func(txCtx context.Context) error {
		leakedRollbackCtx = txCtx
		return errors.New("abort")
	})
	assertExpired("after rollback", leakedRollbackCtx)

	// 并发测试：多个 goroutine 同时尝试复用过期 txCtx，验证无竞态且全部被拒绝。
	var wg sync.WaitGroup
	var rejectedConcurrent atomic.Int32
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := mgr.DB(leakedCommitCtx); errors.Is(err, tx.ErrTxExpired) {
				rejectedConcurrent.Add(1)
			}
		}()
	}
	wg.Wait()
	if rejectedConcurrent.Load() != 16 {
		t.Fatalf("expected all 16 concurrent expired calls rejected, got %d", rejectedConcurrent.Load())
	}

	if len(rejected) != 2 {
		t.Fatalf("expected 2 rejected AfterCommit reports, got %v", rejected)
	}
	// 2 次成功提交（主事务 + AfterCommit 内新事务）+ 1 次回滚。
	begins, commits, rollbacks, _ := state.snapshot()
	if begins != 3 || commits != 2 || rollbacks != 1 {
		t.Fatalf("unexpected tx counts: begins=%d commits=%d rollbacks=%d", begins, commits, rollbacks)
	}
}

func TestAfterCommitPanicIsolation(t *testing.T) {
	db, state := openStubGormDB(t)

	var panicValues []any
	var panicStacks []string
	mgr, err := tx.NewManager(db, tx.WithAfterCommitPanicHandler(func(_ context.Context, recovered any, stack []byte) {
		panicValues = append(panicValues, recovered)
		panicStacks = append(panicStacks, string(stack))
		// 即使 panic 上报器自身再 panic，也不得影响已提交事务返回 nil 或阻断后续钩子。
		panic("handler secondary panic")
	}))
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}

	var ran []string
	err = mgr.InTx(context.Background(), func(txCtx context.Context) error {
		mgr.AfterCommit(txCtx, func(context.Context) {
			ran = append(ran, "hook-1")
		})
		mgr.AfterCommit(txCtx, func(context.Context) {
			ran = append(ran, "hook-2-before-panic")
			panic("hook-2 boom")
		})
		mgr.AfterCommit(txCtx, func(context.Context) {
			ran = append(ran, "hook-3")
		})
		return nil
	})
	if err != nil {
		t.Fatalf("committed transaction must return nil even if AfterCommit hook panics, got %v", err)
	}

	wantRan := []string{"hook-1", "hook-2-before-panic", "hook-3"}
	if !reflect.DeepEqual(ran, wantRan) {
		t.Fatalf("unexpected hook execution sequence: got %v want %v", ran, wantRan)
	}
	if len(panicValues) != 1 || panicValues[0] != "hook-2 boom" {
		t.Fatalf("expected captured hook panic, got %v", panicValues)
	}
	if len(panicStacks) != 1 || !strings.Contains(panicStacks[0], "TestAfterCommitPanicIsolation") {
		t.Fatalf("expected non-empty stack trace containing test symbol, got %v", panicStacks)
	}
	_, commits, rollbacks, _ := state.snapshot()
	if commits != 1 || rollbacks != 0 {
		t.Fatalf("expected committed tx, commits=%d rollbacks=%d", commits, rollbacks)
	}
}

func TestNoActiveTxAndOptionsConflict(t *testing.T) {
	db, _ := openStubGormDB(t)
	var rejected []error
	mgr, err := tx.NewManager(db, tx.WithAfterCommitRejectHandler(func(_ context.Context, err error) {
		rejected = append(rejected, err)
	}))
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}

	bg := context.Background()
	if _, err := mgr.DB(bg); err != nil {
		t.Fatalf("DB without tx should return root db, got %v", err)
	}
	if _, err := mgr.TxDB(bg); !errors.Is(err, tx.ErrNoActiveTx) {
		t.Fatalf("TxDB without tx expected ErrNoActiveTx, got %v", err)
	}
	if err := mgr.RegisterAfterCommit(bg, func(context.Context) {}); !errors.Is(err, tx.ErrNoActiveTx) {
		t.Fatalf("RegisterAfterCommit without tx expected ErrNoActiveTx, got %v", err)
	}
	hookRan := false
	mgr.AfterCommit(bg, func(context.Context) { hookRan = true })
	if hookRan {
		t.Fatal("AfterCommit outside tx must never run")
	}
	if len(rejected) != 1 || !errors.Is(rejected[0], tx.ErrNoActiveTx) {
		t.Fatalf("expected ErrNoActiveTx reject report, got %v", rejected)
	}

	// 嵌套事务传入冲突选项应拒绝，并可正常回滚外层（不提交）。
	err = mgr.InTx(bg, func(txCtx context.Context) error {
		return mgr.InTxWithOptions(txCtx, &sql.TxOptions{ReadOnly: true}, func(context.Context) error {
			return nil
		})
	})
	if !errors.Is(err, tx.ErrTxOptionsConflict) {
		t.Fatalf("expected ErrTxOptionsConflict, got %v", err)
	}
}

// opaquePool 模拟可开启事务但不暴露 GetDBConn 的自定义 GORM 连接池。
type opaquePool struct{ *sql.DB }

func TestOpaquePoolIdentitiesRejectCrossDBTransactions(t *testing.T) {
	openOpaque := func() (*gorm.DB, *stubDBState) {
		t.Helper()
		state := &stubDBState{}
		sqlDB := sql.OpenDB(&stubConnector{state: state})
		t.Cleanup(func() { _ = sqlDB.Close() })
		db, err := gorm.Open(postgres.New(postgres.Config{Conn: &opaquePool{DB: sqlDB}}), &gorm.Config{
			DisableAutomaticPing: true,
			Logger:               gormlogger.Discard,
		})
		if err != nil {
			t.Fatalf("open opaque pool: %v", err)
		}
		if _, err := db.DB(); err == nil {
			t.Fatal("opaque pool must exercise fallback identity")
		}
		return db, state
	}

	dbA, stateA := openOpaque()
	dbB, stateB := openOpaque()
	mgrA, err := tx.NewManager(dbA)
	if err != nil {
		t.Fatal(err)
	}
	mgrB, err := tx.NewManager(dbB)
	if err != nil {
		t.Fatal(err)
	}

	err = mgrA.InTx(context.Background(), func(ctx context.Context) error {
		if mgrB.InActiveTx(ctx) {
			t.Error("independent opaque pool must not share the active transaction")
		}
		if _, err := mgrB.DB(ctx); !errors.Is(err, tx.ErrDBMismatch) {
			t.Errorf("DB: expected ErrDBMismatch, got %v", err)
		}
		if _, err := mgrB.TxDB(ctx); !errors.Is(err, tx.ErrDBMismatch) {
			t.Errorf("TxDB: expected ErrDBMismatch, got %v", err)
		}
		if err := mgrB.InTx(ctx, func(context.Context) error {
			t.Error("cross-DB callback must not execute")
			return nil
		}); !errors.Is(err, tx.ErrDBMismatch) {
			t.Errorf("InTx: expected ErrDBMismatch, got %v", err)
		}
		if err := mgrB.RegisterAfterCommit(ctx, func(context.Context) {
			t.Error("cross-DB hook must not execute")
		}); !errors.Is(err, tx.ErrDBMismatch) {
			t.Errorf("RegisterAfterCommit: expected ErrDBMismatch, got %v", err)
		}
		// 被拒绝的跨库访问不得破坏 A 的正常事务。
		return mgrA.InTx(ctx, func(inner context.Context) error {
			handle, err := mgrA.TxDB(inner)
			if err != nil {
				return err
			}
			return handle.Exec("INSERT INTO items VALUES (1)").Error
		})
	})
	if err != nil {
		t.Fatalf("same-pool nested transaction failed: %v", err)
	}
	if begins, commits, rollbacks, queries := stateA.snapshot(); begins != 1 || commits != 1 || rollbacks != 0 || len(queries) != 1 {
		t.Fatalf("unexpected A activity: begins=%d commits=%d rollbacks=%d queries=%v", begins, commits, rollbacks, queries)
	}
	if begins, commits, rollbacks, queries := stateB.snapshot(); begins != 0 || commits != 0 || rollbacks != 0 || len(queries) != 0 {
		t.Fatalf("B must stay untouched: begins=%d commits=%d rollbacks=%d queries=%v", begins, commits, rollbacks, queries)
	}
}

func TestSwallowedNestedOptionsConflictForcesRollback(t *testing.T) {
	for name, opts := range map[string]*sql.TxOptions{
		"read-only": {ReadOnly: true},
		"isolation": {Isolation: sql.LevelSerializable},
	} {
		t.Run(name, func(t *testing.T) {
			db, state := openStubGormDB(t)
			mgr, err := tx.NewManager(db)
			if err != nil {
				t.Fatal(err)
			}
			hookCalled := false
			err = mgr.InTx(context.Background(), func(ctx context.Context) error {
				handle, err := mgr.TxDB(ctx)
				if err != nil {
					return err
				}
				if err := handle.Exec("INSERT INTO items VALUES (1)").Error; err != nil {
					return err
				}
				mgr.AfterCommit(ctx, func(context.Context) { hookCalled = true })
				innerErr := mgr.InTxWithOptions(ctx, opts, func(context.Context) error {
					t.Error("conflicting callback must not execute")
					return nil
				})
				if !errors.Is(innerErr, tx.ErrTxOptionsConflict) {
					t.Fatalf("expected ErrTxOptionsConflict, got %v", innerErr)
				}
				return nil // 外层吞掉申请失败，仍必须整体回滚。
			})
			if !errors.Is(err, tx.ErrRollbackOnly) || !errors.Is(err, tx.ErrTxOptionsConflict) {
				t.Fatalf("expected rollback-only preserving options conflict, got %v", err)
			}
			if hookCalled {
				t.Fatal("AfterCommit must not execute after options conflict")
			}
			begins, commits, rollbacks, _ := state.snapshot()
			if begins != 1 || commits != 0 || rollbacks != 1 {
				t.Fatalf("outer transaction must roll back: begins=%d commits=%d rollbacks=%d", begins, commits, rollbacks)
			}
		})
	}
}
