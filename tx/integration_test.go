//go:build integration

package tx_test

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/fireflycore/go-utils/tlsx"
	"github.com/fireflycore/gormx"
	"github.com/fireflycore/gormx/tx"
	"github.com/jackc/pgx/v5"
	"gorm.io/gorm"
)

type remotePGEnv struct {
	primary   *gormx.PostgresConfig
	secondary *gormx.PostgresConfig
}

type txTestRecord struct {
	ID   string `gorm:"type:uuid;primaryKey;default:uuidv7()"`
	Name string `gorm:"type:text;not null"`
}

func loadRemotePGEnv(t *testing.T) remotePGEnv {
	t.Helper()

	var missing []string

	caCert := strings.TrimSpace(os.Getenv("FIREFLY_IT_PG_CA_CERT"))
	clientCert := strings.TrimSpace(os.Getenv("FIREFLY_IT_PG_CLIENT_CERT"))
	clientKey := strings.TrimSpace(os.Getenv("FIREFLY_IT_PG_CLIENT_KEY"))
	if certDir := strings.TrimSpace(os.Getenv("FIREFLY_IT_PG_CERT_DIR")); certDir != "" {
		if caCert == "" {
			caCert = filepath.Join(certDir, "ca.pem")
		}
		if clientCert == "" {
			clientCert = filepath.Join(certDir, "client.pem")
		}
		if clientKey == "" {
			clientKey = filepath.Join(certDir, "client-key.pem")
		}
	}

	checkFile := func(envName, path string) {
		if path == "" {
			missing = append(missing, envName+" (or FIREFLY_IT_PG_CERT_DIR)")
			return
		}
		info, err := os.Stat(path)
		if err != nil || info.IsDir() {
			missing = append(missing, fmt.Sprintf("%s=%q not readable file", envName, path))
		}
	}
	checkFile("FIREFLY_IT_PG_CA_CERT", caCert)
	checkFile("FIREFLY_IT_PG_CLIENT_CERT", clientCert)
	checkFile("FIREFLY_IT_PG_CLIENT_KEY", clientKey)

	tlsCfg := &tlsx.TLS{
		CaCert:        caCert,
		ClientCert:    clientCert,
		ClientCertKey: clientKey,
	}

	primaryDSN := strings.TrimSpace(os.Getenv("FIREFLY_IT_PG_DSN"))
	secondaryDSN := strings.TrimSpace(os.Getenv("FIREFLY_IT_PG_SECONDARY_DSN"))

	var primaryCfg, secondaryCfg *gormx.PostgresConfig
	if primaryDSN != "" || secondaryDSN != "" {
		if primaryDSN == "" {
			missing = append(missing, "FIREFLY_IT_PG_DSN")
		} else {
			cfg, err := postgresConfigFromDSN(primaryDSN, tlsCfg)
			if err != nil {
				missing = append(missing, "FIREFLY_IT_PG_DSN invalid: "+err.Error())
			} else {
				primaryCfg = cfg
			}
		}
		if secondaryDSN == "" {
			missing = append(missing, "FIREFLY_IT_PG_SECONDARY_DSN")
		} else {
			cfg, err := postgresConfigFromDSN(secondaryDSN, tlsCfg)
			if err != nil {
				missing = append(missing, "FIREFLY_IT_PG_SECONDARY_DSN invalid: "+err.Error())
			} else {
				secondaryCfg = cfg
			}
		}
	} else {
		addr := strings.TrimSpace(os.Getenv("FIREFLY_IT_PG_ADDR"))
		user := strings.TrimSpace(os.Getenv("FIREFLY_IT_PG_USER"))
		pass := os.Getenv("FIREFLY_IT_PG_PASSWORD")
		primaryDB := strings.TrimSpace(os.Getenv("FIREFLY_IT_PG_DB"))
		secondaryDB := strings.TrimSpace(os.Getenv("FIREFLY_IT_PG_SECONDARY_DB"))

		if addr == "" {
			missing = append(missing, "FIREFLY_IT_PG_ADDR (or FIREFLY_IT_PG_DSN)")
		}
		if user == "" {
			missing = append(missing, "FIREFLY_IT_PG_USER (or FIREFLY_IT_PG_DSN)")
		}
		if pass == "" {
			missing = append(missing, "FIREFLY_IT_PG_PASSWORD (or FIREFLY_IT_PG_DSN)")
		}
		if primaryDB == "" {
			missing = append(missing, "FIREFLY_IT_PG_DB (or FIREFLY_IT_PG_DSN)")
		}
		if secondaryDB == "" {
			missing = append(missing, "FIREFLY_IT_PG_SECONDARY_DB (or FIREFLY_IT_PG_SECONDARY_DSN)")
		}
		if len(missing) == 0 {
			primaryCfg = buildPostgresConfig(addr, primaryDB, user, pass, tlsCfg)
			secondaryCfg = buildPostgresConfig(addr, secondaryDB, user, pass, tlsCfg)
		}
	}

	if len(missing) > 0 {
		t.Fatalf("missing remote PostgreSQL integration test configuration (refusing to fallback or skip): %s", strings.Join(missing, "; "))
	}

	if primaryCfg.Address == secondaryCfg.Address && primaryCfg.Database == secondaryCfg.Database {
		t.Fatalf("primary and secondary databases must be distinct for cross-DB misuse test: %s/%s", primaryCfg.Address, primaryCfg.Database)
	}

	return remotePGEnv{
		primary:   primaryCfg,
		secondary: secondaryCfg,
	}
}

func postgresConfigFromDSN(raw string, tlsCfg *tlsx.TLS) (*gormx.PostgresConfig, error) {
	// 同时支持 postgres:// URL 与 key=value DSN。
	if strings.HasPrefix(raw, "postgres://") || strings.HasPrefix(raw, "postgresql://") {
		u, err := url.Parse(raw)
		if err != nil {
			return nil, err
		}
		host := u.Hostname()
		port := u.Port()
		if port == "" {
			port = "5432"
		}
		dbName := strings.TrimPrefix(u.Path, "/")
		user := ""
		pass := ""
		if u.User != nil {
			user = u.User.Username()
			pass, _ = u.User.Password()
		}
		if host == "" || dbName == "" || user == "" {
			return nil, errors.New("host, dbname, and user are required")
		}
		return buildPostgresConfig(host+":"+port, dbName, user, pass, tlsCfg), nil
	}

	parsed, err := pgx.ParseConfig(raw)
	if err != nil {
		return nil, err
	}
	if parsed.Host == "" || parsed.Database == "" || parsed.User == "" {
		return nil, errors.New("host, dbname, and user are required")
	}
	addr := fmt.Sprintf("%s:%d", parsed.Host, parsed.Port)
	return buildPostgresConfig(addr, parsed.Database, parsed.User, parsed.Password, tlsCfg), nil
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

func openRemotePG(t *testing.T, cfg *gormx.PostgresConfig) *gorm.DB {
	t.Helper()
	pg, err := gormx.NewPostgres(cfg)
	if err != nil {
		t.Fatalf("connect remote postgres %s/%s: %v", cfg.Address, cfg.Database, err)
	}
	sqlDB, err := pg.DB.DB()
	if err != nil {
		t.Fatalf("extract sql.DB %s/%s: %v", cfg.Address, cfg.Database, err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := sqlDB.PingContext(ctx); err != nil {
		t.Fatalf("ping remote postgres %s/%s: %v", cfg.Address, cfg.Database, err)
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
	env := loadRemotePGEnv(t)
	dbA := openRemotePG(t, env.primary)
	dbB := openRemotePG(t, env.secondary)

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
}
