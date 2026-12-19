package gormx

import (
	"slices"

	"github.com/fireflycore/go-utils/tlsx"
	"github.com/fireflycore/gormx/logger"
	loger "gorm.io/gorm/logger"
)

// Config 为 gorm 初始化所需的配置项集合。
type Config struct {
	// 1-postgres 2-oracle 3-sqlite 4-mysql 5-mssql
	// Type 表示数据库类型枚举。
	Type uint32 `json:"type"`
	// TLS加密配置（生产环境建议启用），如果不为null则启用tls加密
	// Tls 为 TLS 配置，非空时启用 TLS。
	Tls *tlsx.TLS `json:"tls"`

	// Address 为数据库地址，一般为 host:port。
	Address string `json:"address"`
	// Database 为数据库名称。
	Database string `json:"database"`
	// Username 为数据库用户名。
	Username string `json:"username"`
	// Password 为数据库密码。
	Password string `json:"password"`

	// 表名前缀
	// TablePrefix 会拼接到 gorm 的表名之前。
	TablePrefix string `json:"table_prefix"`

	// 最大打开连接数（建议：根据负载设置，默认100），0表示无限制（不推荐生产环境使用）
	// MaxOpenConnects 会设置到 database/sql 连接池的 MaxOpenConns。
	MaxOpenConnects int `json:"max_open_connects"`
	// 最大空闲连接数（建议：保持适当空闲连接减少握手开销），0表示无限制（需配合max_open_connects使用）
	// MaxIdleConnects 会设置到 database/sql 连接池的 MaxIdleConns。
	MaxIdleConnects int `json:"max_idle_connects"`
	// 连接最大生命周期（单位：秒，建议：300-600秒），超时后连接会被强制回收重建
	// ConnMaxLifeTime 会设置到 database/sql 连接池的 ConnMaxLifetime（按秒）。
	ConnMaxLifeTime int `json:"conn_max_life_time"`

	// 是否为单数表名
	// SingularTable 为 true 时，表名不做复数化。
	SingularTable bool `json:"singular_table"`
	// 是否禁用物理外键
	// DisableForeignKeyConstraintWhenMigrating 为 true 时，自动迁移时不创建物理外键。
	DisableForeignKeyConstraintWhenMigrating bool `json:"disable_foreign_key_constraint_when_migrating"`
	// 是否跳过默认事务（特殊场景使用，如批量导入）
	// SkipDefaultTransaction 为 true 时，gorm 默认写操作不启事务。
	SkipDefaultTransaction bool `json:"skip_default_transaction"`
	// 是否启用预处理语句（安全建议：始终开启防止SQL注入）
	// PrepareStmt 为 true 时，gorm 将启用预处理语句缓存。
	PrepareStmt bool `json:"prepare_stmt"`

	// Logger 控制 SQL 日志总开关。开启后通过 OTel Logs 上报，WithLoggerConsole 可额外开启控制台输出。
	// 日志关联上下文中的活动 Span，默认不创建 SQL 子 Span。
	Logger bool `json:"logger"`
	// LoggerLevel 使用 GORM 枚举：1=Silent、2=Error、3=Warn、4=Info。
	// 未配置或为 0 时保持 Info，不改变既有服务的普通 SQL 日志行为。
	LoggerLevel loger.LogLevel `json:"logger_level,omitempty"`

	// tables 为需要迁移的表结构，用于 AutoMigrate。
	tables []interface{} `json:"-"`
	// autoMigrate 控制 NewMysql/NewPostgres 是否执行 AutoMigrate。
	autoMigrate bool `json:"-"`
	// loggerConsole 控制是否输出到控制台。
	loggerConsole bool `json:"-"`
	// sqlSpan 由业务数据层在创建连接前开启。
	sqlSpan bool `json:"-"`
	// loggerIgnoreFiles 由业务服务在数据层注册，不从数据库连接配置读取。
	loggerIgnoreFiles []string `json:"-"`
	// identityReader 由框架接入层注入，仅提供可信日志身份；未配置时不推断身份。
	identityReader logger.LogIdentityReader
}

// WithLoggerConsole 设置是否将 SQL 日志输出到控制台。
func (c *Config) WithLoggerConsole(state bool) {
	c.loggerConsole = state
}

// WithSQLSpan 为通过日志过滤的 SQL 记录子 Span。仅在上级 Span 正在记录时生效。
func (c *Config) WithSQLSpan(enabled bool) {
	c.sqlSpan = enabled
}

// WithLoggerIgnoreFiles 设置忽略普通成功 SQL 日志的来源文件，重复调用会覆盖旧列表。
// 支持完整文件路径或按目录段匹配的后缀，不含行号。慢 SQL 和错误仍按日志级别输出。
func (c *Config) WithLoggerIgnoreFiles(files []string) {
	c.loggerIgnoreFiles = slices.Clone(files)
}

// WithTables 设置需要迁移的表结构。
func (c *Config) WithTables(tables []interface{}) {
	c.tables = tables
}

// WithAutoMigrate 设置是否在初始化连接后自动迁移表结构。
func (c *Config) WithAutoMigrate(state bool) {
	c.autoMigrate = state
}

// WithLogIdentityReader 配置 SQL 日志的可信身份读取器，应在初始化数据库前装配。
// 读取器负责将框架已验证的身份投影为五项字段，ORM 不解析原始 token 或 metadata。
func (c *Config) WithLogIdentityReader(reader logger.LogIdentityReader) {
	c.identityReader = reader
}
