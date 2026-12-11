package logger

import "gorm.io/gorm"

// unfilteredSourceSQL 从独立文件执行查询，验证过滤只匹配直接来源而非整条调用栈。
func unfilteredSourceSQL(db *gorm.DB) error {
	return db.Exec("SELECT ?", "private-value").Error
}
