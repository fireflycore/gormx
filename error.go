package gormx

import (
	"errors"

	"github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
)

// MapRecordNotFound 仅在查询必须命中时使用，保留原始错误供业务层包装。
func MapRecordNotFound[O any, E error](err error, wrap func(error, ...O) E) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return wrap(err)
	}
	return err
}

// MapDuplicateKey 兼容 GORM 翻译后的错误及 PostgreSQL、MySQL 的原始唯一键冲突。
func MapDuplicateKey[O any, E error](err error, wrap func(error, ...O) E) error {
	var pg interface{ SQLState() string }
	var my *mysql.MySQLError
	if errors.Is(err, gorm.ErrDuplicatedKey) ||
		(errors.As(err, &pg) && pg.SQLState() == "23505") ||
		(errors.As(err, &my) && my.Number == 1062) {
		return wrap(err)
	}
	return err
}

// CheckWrite 在写入必须命中至少一行时使用，零行的含义由调用方决定。
func CheckWrite[O any, E error](result *gorm.DB, missing func(...O) E) error {
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return missing()
	}
	return nil
}
