//go:build integration

package tx_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/fireflycore/go-utils/tlsx"
	"github.com/fireflycore/gormx"
	"github.com/fireflycore/gormx/internal/testutil/testconfig"
	"github.com/fireflycore/gormx/tx"
	"gorm.io/gorm"
)

type postgresTestEnv struct {
	primary   *gormx.PostgresConfig
	secondary *gormx.PostgresConfig
}

type txTestRecord struct {
	Id   string `gorm:"type:uuid;primaryKey;default:uuidv7()"`
	Name string `gorm:"type:text;not null"`
}

type postgresTestConfig struct {
	Address           string    `json:"address"`
	Database          string    `json:"database"`
	SecondaryDatabase string    `json:"secondary_database"`
	Username          string    `json:"username"`
	Password          string    `json:"password"`
	TLS               *tlsx.TLS `json:"tls"`
}

func loadPostgresTestConfig(t *testing.T) postgresTestEnv {
	t.Helper()
	var settings struct {
		Postgres *postgresTestConfig `json:"postgres"`
	}
	directory := testconfig.Load(t, &settings)
	cfg := settings.Postgres
	if cfg == nil || cfg.Address == "" || cfg.Database == "" || cfg.SecondaryDatabase == "" || cfg.Username == "" || cfg.Password == "" {
		t.Skip("PostgreSQL test requires postgres connection settings and two databases in test configuration; see test.md")
	}
	if cfg.Database == cfg.SecondaryDatabase {
		t.Fatal("PostgreSQL test databases must be distinct")
	}
	if cfg.TLS != nil {
		cfg.TLS.CaCert = testconfig.File(t, directory, "postgres.tls.ca_cert", cfg.TLS.CaCert)
		cfg.TLS.ClientCert = testconfig.File(t, directory, "postgres.tls.client_cert", cfg.TLS.ClientCert)
		cfg.TLS.ClientCertKey = testconfig.File(t, directory, "postgres.tls.client_cert_key", cfg.TLS.ClientCertKey)
	}
	return postgresTestEnv{
		primary:   buildPostgresConfig(cfg.Address, cfg.Database, cfg.Username, cfg.Password, cfg.TLS),
		secondary: buildPostgresConfig(cfg.Address, cfg.SecondaryDatabase, cfg.Username, cfg.Password, cfg.TLS),
	}
}

func buildPostgresConfig(addr, dbName, user, password string, tlsCfg *tlsx.TLS) *gormx.PostgresConfig {
	return &gormx.PostgresConfig{
		Config: gormx.Config{
			Address:         addr,
			Database:        dbName,
			Username:        user,
			Password:        password,
			Tls:             tlsCfg,
			MaxOpenConnects: 5,
			MaxIdleConnects: 2,
			ConnMaxLifeTime: 300,
			SingularTable:   true,
			PrepareStmt:     false,
		},
	}
}

func openTestPostgres(t *testing.T, cfg *gormx.PostgresConfig) *gorm.DB {
	t.Helper()
	pg, err := gormx.NewPostgres(cfg)
	if err != nil {
		t.Fatalf("connect test postgres %s/%s: %v", cfg.Address, cfg.Database, err)
	}
	sqlDB, err := pg.DB.DB()
	if err != nil {
		t.Fatalf("extract sql.DB %s/%s: %v", cfg.Address, cfg.Database, err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := sqlDB.PingContext(ctx); err != nil {
		t.Fatalf("ping test postgres %s/%s: %v", cfg.Address, cfg.Database, err)
	}
	return pg.DB
}

func createTempTestTable(t *testing.T, db *gorm.DB, prefix string) string {
	t.Helper()
	tableName := fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	createSQL := fmt.Sprintf(`CREATE TABLE %s (id uuid PRIMARY KEY DEFAULT uuidv7(), name text NOT NULL)`, tableName)
	if err := db.Exec(createSQL).Error; err != nil {
		t.Fatalf("create table %s: %v", tableName, err)
	}
	t.Cleanup(func() {
		_ = db.Exec(fmt.Sprintf(`DROP TABLE IF EXISTS %s`, tableName)).Error
	})
	return tableName
}

func countRows(t *testing.T, db *gorm.DB, tableName string) int64 {
	t.Helper()
	var count int64
	if err := db.Table(tableName).Count(&count).Error; err != nil {
		t.Fatalf("count rows in %s: %v", tableName, err)
	}
	return count
}

func TestRemotePostgreSQLTxInvariants(t *testing.T) {
	env := loadPostgresTestConfig(t)
	dbA := openTestPostgres(t, env.primary)
	dbB := openTestPostgres(t, env.secondary)

	// 1. 基础连通与 PostgreSQL 18 + uuidv7() 核对。
	var pgVersion, generatedUUID string
	if err := dbA.Raw("SELECT version()").Scan(&pgVersion).Error; err != nil {
		t.Fatalf("query version failed: %v", err)
	}
	if err := dbA.Raw("SELECT uuidv7()::text").Scan(&generatedUUID).Error; err != nil {
		t.Fatalf("query uuidv7() failed: %v", err)
	}
	t.Logf("connected primary=%s secondary=%s version=%q sample_uuidv7=%s",
		env.primary.Database, env.secondary.Database, pgVersion, generatedUUID)

	tableA := createTempTestTable(t, dbA, "it_gormx_tx_a")
	tableB := createTempTestTable(t, dbB, "it_gormx_tx_b")

	t.Run("normal commit and visible in AfterCommit", func(t *testing.T) {
		mgrA, err := tx.NewManager(dbA)
		if err != nil {
			t.Fatalf("new manager A: %v", err)
		}

		var hookOrder []string
		var visibleInHook int64

		err = mgrA.InTx(context.Background(), func(txCtx context.Context) error {
			txDB, err := mgrA.TxDB(txCtx)
			if err != nil {
				return err
			}
			if err := txDB.Table(tableA).Create(&txTestRecord{Name: "commit-1"}).Error; err != nil {
				return err
			}
			mgrA.AfterCommit(txCtx, func(hookCtx context.Context) {
				hookOrder = append(hookOrder, "outer-1")
				// 在 AfterCommit 触发时刻，使用独立非事务查询必须立即看到已提交数据。
				readDB, err := mgrA.DB(hookCtx)
				if err != nil {
					t.Errorf("mgrA.DB(hookCtx) failed: %v", err)
					return
				}
				if err := readDB.Table(tableA).Where("name IN ?", []string{"commit-1", "commit-2"}).Count(&visibleInHook).Error; err != nil {
					t.Errorf("query in AfterCommit failed: %v", err)
				}
			})

			// 嵌套写入并在内层注册回调：内层返回时尚未提交，不得触发。
			if err := mgrA.InTx(txCtx, func(innerCtx context.Context) error {
				innerDB, err := mgrA.DB(innerCtx)
				if err != nil {
					return err
				}
				if err := innerDB.Table(tableA).Create(&txTestRecord{Name: "commit-2"}).Error; err != nil {
					return err
				}
				mgrA.AfterCommit(innerCtx, func(context.Context) {
					hookOrder = append(hookOrder, "inner-1")
				})
				return nil
			}); err != nil {
				return err
			}
			if len(hookOrder) != 0 {
				t.Fatalf("inner AfterCommit fired prematurely: %v", hookOrder)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("normal commit failed: %v", err)
		}
		if visibleInHook != 2 {
			t.Fatalf("expected 2 committed rows visible inside AfterCommit, got %d", visibleInHook)
		}
		if want := []string{"outer-1", "inner-1"}; !reflect.DeepEqual(hookOrder, want) {
			t.Fatalf("unexpected hook order: got %v want %v", hookOrder, want)
		}
		if got := countRows(t, dbA, tableA); got != 2 {
			t.Fatalf("expected 2 rows persisted in %s, got %d", tableA, got)
		}
	})

	t.Run("error rollback skips AfterCommit", func(t *testing.T) {
		mgrA, err := tx.NewManager(dbA)
		if err != nil {
			t.Fatalf("new manager A: %v", err)
		}
		before := countRows(t, dbA, tableA)
		boom := errors.New("forced rollback")
		hookCalled := false

		err = mgrA.InTx(context.Background(), func(txCtx context.Context) error {
			txDB, err := mgrA.TxDB(txCtx)
			if err != nil {
				return err
			}
			if err := txDB.Table(tableA).Create(&txTestRecord{Name: "rollback-row"}).Error; err != nil {
				return err
			}
			mgrA.AfterCommit(txCtx, func(context.Context) { hookCalled = true })
			return boom
		})
		if !errors.Is(err, boom) {
			t.Fatalf("expected boom error, got %v", err)
		}
		if hookCalled {
			t.Fatal("AfterCommit must not run after rollback")
		}
		if after := countRows(t, dbA, tableA); after != before {
			t.Fatalf("expected row count unchanged (%d), got %d", before, after)
		}
	})

	t.Run("inner failure swallowed by outer still rolls back all writes", func(t *testing.T) {
		mgrA, err := tx.NewManager(dbA)
		if err != nil {
			t.Fatalf("new manager A: %v", err)
		}
		before := countRows(t, dbA, tableA)
		innerErr := errors.New("inner domain validation failed")
		hookCalled := false

		err = mgrA.InTx(context.Background(), func(outerCtx context.Context) error {
			outerDB, err := mgrA.TxDB(outerCtx)
			if err != nil {
				return err
			}
			if err := outerDB.Table(tableA).Create(&txTestRecord{Name: "outer-before-inner"}).Error; err != nil {
				return err
			}
			mgrA.AfterCommit(outerCtx, func(context.Context) { hookCalled = true })

			// 内层写入一行后返回业务错误，外层吞掉该错误并继续写入再返回 nil。
			_ = mgrA.InTx(outerCtx, func(innerCtx context.Context) error {
				innerDB, err := mgrA.TxDB(innerCtx)
				if err != nil {
					return err
				}
				if err := innerDB.Table(tableA).Create(&txTestRecord{Name: "inner-dirty-write"}).Error; err != nil {
					return err
				}
				mgrA.AfterCommit(innerCtx, func(context.Context) { hookCalled = true })
				return innerErr
			})

			if err := outerDB.Table(tableA).Create(&txTestRecord{Name: "outer-after-swallow"}).Error; err != nil {
				return err
			}
			return nil
		})

		if !errors.Is(err, tx.ErrRollbackOnly) {
			t.Fatalf("expected ErrRollbackOnly, got %v", err)
		}
		if !errors.Is(err, innerErr) {
			t.Fatalf("expected innerErr preserved in wrapped error, got %v", err)
		}
		if hookCalled {
			t.Fatal("AfterCommit must not run when rollback-only triggers rollback")
		}
		if after := countRows(t, dbA, tableA); after != before {
			t.Fatalf("all writes must roll back: before=%d after=%d", before, after)
		}
	})

	t.Run("cross-DB misuse rejected without leaking writes to secondary DB", func(t *testing.T) {
		mgrA, err := tx.NewManager(dbA)
		if err != nil {
			t.Fatalf("new manager A: %v", err)
		}
		var bRejectErr error
		mgrB, err := tx.NewManager(dbB, tx.WithAfterCommitRejectHandler(func(_ context.Context, err error) {
			bRejectErr = err
		}))
		if err != nil {
			t.Fatalf("new manager B: %v", err)
		}

		beforeA := countRows(t, dbA, tableA)
		beforeB := countRows(t, dbB, tableB)
		wrongHookRan := false

		err = mgrA.InTx(context.Background(), func(txCtxA context.Context) error {
			dbHandleA, err := mgrA.TxDB(txCtxA)
			if err != nil {
				return err
			}
			if err := dbHandleA.Table(tableA).Create(&txTestRecord{Name: "cross-db-a-ok"}).Error; err != nil {
				return err
			}

			if _, err := mgrB.DB(txCtxA); !errors.Is(err, tx.ErrDBMismatch) {
				t.Fatalf("mgrB.DB(txCtxA) expected ErrDBMismatch, got %v", err)
			}
			if _, err := mgrB.TxDB(txCtxA); !errors.Is(err, tx.ErrDBMismatch) {
				t.Fatalf("mgrB.TxDB(txCtxA) expected ErrDBMismatch, got %v", err)
			}
			if err := mgrB.InTx(txCtxA, func(context.Context) error { return nil }); !errors.Is(err, tx.ErrDBMismatch) {
				t.Fatalf("mgrB.InTx(txCtxA) expected ErrDBMismatch, got %v", err)
			}
			if err := mgrB.RegisterAfterCommit(txCtxA, func(context.Context) { wrongHookRan = true }); !errors.Is(err, tx.ErrDBMismatch) {
				t.Fatalf("mgrB.RegisterAfterCommit(txCtxA) expected ErrDBMismatch, got %v", err)
			}
			mgrB.AfterCommit(txCtxA, func(context.Context) { wrongHookRan = true })
			return nil
		})
		if err != nil {
			t.Fatalf("mgrA.InTx failed: %v", err)
		}
		if wrongHookRan {
			t.Fatal("cross-DB AfterCommit hook must never run")
		}
		if !errors.Is(bRejectErr, tx.ErrDBMismatch) {
			t.Fatalf("expected reject handler to receive ErrDBMismatch, got %v", bRejectErr)
		}
		if gotA := countRows(t, dbA, tableA); gotA != beforeA+1 {
			t.Fatalf("expected primary DB +1 row, before=%d after=%d", beforeA, gotA)
		}
		if gotB := countRows(t, dbB, tableB); gotB != beforeB {
			t.Fatalf("expected secondary DB untouched, before=%d after=%d", beforeB, gotB)
		}
	})

	t.Run("expired tx context rejected after commit and rollback", func(t *testing.T) {
		mgrA, err := tx.NewManager(dbA)
		if err != nil {
			t.Fatalf("new manager A: %v", err)
		}

		var committedCtx context.Context
		if err := mgrA.InTx(context.Background(), func(txCtx context.Context) error {
			committedCtx = txCtx
			txDB, err := mgrA.TxDB(txCtx)
			if err != nil {
				return err
			}
			return txDB.Table(tableA).Create(&txTestRecord{Name: "expired-check-ok"}).Error
		}); err != nil {
			t.Fatalf("commit tx failed: %v", err)
		}

		for name, ctxToCheck := range map[string]context.Context{"committed": committedCtx} {
			if _, err := mgrA.DB(ctxToCheck); !errors.Is(err, tx.ErrTxExpired) {
				t.Fatalf("%s: DB expected ErrTxExpired, got %v", name, err)
			}
			if _, err := mgrA.TxDB(ctxToCheck); !errors.Is(err, tx.ErrTxExpired) {
				t.Fatalf("%s: TxDB expected ErrTxExpired, got %v", name, err)
			}
			if err := mgrA.InTx(ctxToCheck, func(context.Context) error { return nil }); !errors.Is(err, tx.ErrTxExpired) {
				t.Fatalf("%s: InTx expected ErrTxExpired, got %v", name, err)
			}
			if err := mgrA.RegisterAfterCommit(ctxToCheck, func(context.Context) {}); !errors.Is(err, tx.ErrTxExpired) {
				t.Fatalf("%s: RegisterAfterCommit expected ErrTxExpired, got %v", name, err)
			}
		}

		var rolledBackCtx context.Context
		_ = mgrA.InTx(context.Background(), func(txCtx context.Context) error {
			rolledBackCtx = txCtx
			return errors.New("force abort")
		})
		if _, err := mgrA.DB(rolledBackCtx); !errors.Is(err, tx.ErrTxExpired) {
			t.Fatalf("rolled-back ctx: DB expected ErrTxExpired, got %v", err)
		}
		if _, err := mgrA.TxDB(rolledBackCtx); !errors.Is(err, tx.ErrTxExpired) {
			t.Fatalf("rolled-back ctx: TxDB expected ErrTxExpired, got %v", err)
		}
	})

	t.Run("AfterCommit hook panic isolated without turning committed tx into failure", func(t *testing.T) {
		var capturedPanic any
		mgrA, err := tx.NewManager(dbA, tx.WithAfterCommitPanicHandler(func(_ context.Context, recovered any, _ []byte) {
			capturedPanic = recovered
		}))
		if err != nil {
			t.Fatalf("new manager A: %v", err)
		}

		before := countRows(t, dbA, tableA)
		var hookTrace []string

		err = mgrA.InTx(context.Background(), func(txCtx context.Context) error {
			txDB, err := mgrA.TxDB(txCtx)
			if err != nil {
				return err
			}
			if err := txDB.Table(tableA).Create(&txTestRecord{Name: "commit-despite-hook-panic"}).Error; err != nil {
				return err
			}
			mgrA.AfterCommit(txCtx, func(context.Context) {
				hookTrace = append(hookTrace, "hook-1")
			})
			mgrA.AfterCommit(txCtx, func(context.Context) {
				hookTrace = append(hookTrace, "hook-2-panic")
				panic("simulated relay notify panic")
			})
			mgrA.AfterCommit(txCtx, func(context.Context) {
				hookTrace = append(hookTrace, "hook-3")
			})
			return nil
		})
		if err != nil {
			t.Fatalf("committed tx must return nil despite hook panic, got %v", err)
		}
		if capturedPanic != "simulated relay notify panic" {
			t.Fatalf("expected captured panic, got %v", capturedPanic)
		}
		if want := []string{"hook-1", "hook-2-panic", "hook-3"}; !reflect.DeepEqual(hookTrace, want) {
			t.Fatalf("expected subsequent hooks to continue after panic: got %v want %v", hookTrace, want)
		}
		if after := countRows(t, dbA, tableA); after != before+1 {
			t.Fatalf("expected committed row persisted in PostgreSQL: before=%d after=%d", before, after)
		}
	})

	t.Run("InSavePoint rolls back child writes and hooks while committing parent rejection record", func(t *testing.T) {
		mgrA, err := tx.NewManager(dbA)
		if err != nil {
			t.Fatalf("new manager A: %v", err)
		}

		before := countRows(t, dbA, tableA)
		childHookRan := false
		parentHookRan := false
		bizRejected := errors.New("deterministic rejection")

		err = mgrA.InRootTx(context.Background(), func(root context.Context) error {
			savePointErr := mgrA.InSavePoint(root, func(child context.Context) error {
				childDB, err := mgrA.TxDB(child)
				if err != nil {
					return err
				}
				if err := childDB.Table(tableA).Create(&txTestRecord{Name: "savepoint-rolled-back"}).Error; err != nil {
					return err
				}
				mgrA.AfterCommit(child, func(context.Context) { childHookRan = true })
				return bizRejected
			})
			if !errors.Is(savePointErr, bizRejected) {
				return fmt.Errorf("expected bizRejected from savepoint, got %v", savePointErr)
			}
			parentDB, err := mgrA.TxDB(root)
			if err != nil {
				return err
			}
			if err := parentDB.Table(tableA).Create(&txTestRecord{Name: "parent-rejection-committed"}).Error; err != nil {
				return err
			}
			mgrA.AfterCommit(root, func(context.Context) { parentHookRan = true })
			return nil
		})
		if err != nil {
			t.Fatalf("root tx with savepoint rejection failed: %v", err)
		}
		if childHookRan || !parentHookRan {
			t.Fatalf("unexpected hook states: child=%v parent=%v", childHookRan, parentHookRan)
		}
		if after := countRows(t, dbA, tableA); after != before+1 {
			t.Fatalf("expected only parent rejection row committed: before=%d after=%d", before, after)
		}
	})

	t.Run("InRootTx rejects active external transaction", func(t *testing.T) {
		mgrA, err := tx.NewManager(dbA)
		if err != nil {
			t.Fatalf("new manager A: %v", err)
		}
		err = mgrA.InTx(context.Background(), func(outer context.Context) error {
			if err := mgrA.InRootTx(outer, func(context.Context) error {
				t.Fatal("InRootTx must not run inside active outer tx")
				return nil
			}); !errors.Is(err, tx.ErrExternalTxActive) {
				return fmt.Errorf("expected ErrExternalTxActive, got %v", err)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("outer tx failed: %v", err)
		}
	})
}
