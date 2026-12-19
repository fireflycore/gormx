package gormx

import (
	"time"

	"github.com/fireflycore/gormx/logger"
	loger "gorm.io/gorm/logger"
)

// NewLogger 根据 Config 构造 gorm logger。
func NewLogger(c *Config) loger.Interface {
	// c 为空或未开启 Logger 时，直接丢弃日志输出。
	if c == nil || !c.Logger {
		// Discard 为 gorm 提供的空实现。
		return loger.Discard
	}
	// 零值代表沿用原有 Info，而不是 GORM 中关闭日志的 Silent。
	level := c.LoggerLevel
	if level == 0 {
		level = loger.Info
	}

	// 自定义 logger 同时支持控制台与 OTel 输出；身份读取器只使用显式注入值。
	// 不在 ORM 内装配框架上下文读取逻辑，未提供读取器时保持身份字段为空。
	return logger.NewLogger(logger.Config{
		// Config 复用 gorm 自带的 logger.Config。
		Config: loger.Config{
			// SlowThreshold 为慢 SQL 阈值。
			SlowThreshold: 200 * time.Millisecond,
			LogLevel:      level,
			// Colorful 控制控制台彩色输出。
			Colorful: true,
		},
		// Console 控制是否输出到控制台。
		Console: c.loggerConsole,
		SQLSpan: c.sqlSpan,
		// Database 记录库名，便于日志聚合。
		Database: c.Database,
		// DatabaseType 记录库类型，便于日志聚合。
		DatabaseType: c.Type,
		// IgnoreFiles 由 logger 在构造时复制，避免运行期读取调用方的可变切片。
		IgnoreFiles: c.loggerIgnoreFiles,
	}, c.identityReader)
}
