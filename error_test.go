package gormx_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/fireflycore/gormx"
	"github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

type statementError struct{ error }

func (e *statementError) Unwrap() error { return e.error }

func TestMapStatementError(t *testing.T) {
	wrap := func(err error, _ ...string) *statementError { return &statementError{err} }
	for _, tc := range []struct {
		err                error
		missing, duplicate bool
	}{
		{nil, false, false},
		{context.Canceled, false, false},
		{context.DeadlineExceeded, false, false},
		{gorm.ErrRecordNotFound, true, false},
		{gorm.ErrDuplicatedKey, false, true},
		{&pgconn.PgError{Code: "23505"}, false, true},
		{&pgconn.PgError{Code: "23503"}, false, false},
		{&mysql.MySQLError{Number: 1062}, false, true},
		{&mysql.MySQLError{Number: 1452}, false, false},
	} {
		err := tc.err
		if err != nil {
			err = fmt.Errorf("statement: %w", err)
		}
		check := func(got error, mapped bool) {
			t.Helper()
			var business *statementError
			if errors.As(got, &business) != mapped || !errors.Is(got, err) || (!mapped && got != err) {
				t.Errorf("input %v: mapped=%t, got %#v", err, mapped, got)
			}
		}
		check(gormx.MapRecordNotFound(err, wrap), tc.missing)
		check(gormx.MapDuplicateKey(err, wrap), tc.duplicate)
	}
}

func TestCheckWrite(t *testing.T) {
	conflict := errors.New("version changed")
	missing := func(...string) error { return conflict }
	for _, tc := range []struct {
		result *gorm.DB
		want   error
	}{
		{&gorm.DB{Error: context.Canceled}, context.Canceled},
		{&gorm.DB{}, conflict},
		{&gorm.DB{RowsAffected: 1}, nil},
		{&gorm.DB{RowsAffected: 2}, nil},
	} {
		if got := gormx.CheckWrite(tc.result, missing); got != tc.want {
			t.Errorf("CheckWrite = %v, want %v", got, tc.want)
		}
	}
}
