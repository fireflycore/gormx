## gormx

基于 gorm 的工程化封装，提供：
- MySQL/Postgres 初始化（TLS、连接池、命名策略、可选 AutoMigrate）
- OpenTelemetry SQL 操作日志、可选的 SQL 子 Span 和连接池指标
- 常用模型基类（自增主键、UUIDv7 主键、软删除）
- 常用 scope（分页）
- [本地事务与 AfterCommit](tx/README.md)：DB 身份绑定、rollback-only 嵌套、受控保存点与事务 Context 生命周期

## 安装

```bash
go get github.com/fireflycore/gormx
```

## 快速开始

### MySQL

```go
package main

import (
	"github.com/fireflycore/gormx"
)

func main() {
	conf := &gormx.MysqlConfig{
		Config: gormx.Config{
			Type:            4, // MySQL
			Address:         "127.0.0.1:3306",
			Database:        "demo",
			Username:        "root",
			Password:        "root",
			MaxOpenConnects: 100,
			MaxIdleConnects: 10,
			ConnMaxLifeTime: 600,
			SingularTable:   true,
			PrepareStmt:     true,
			Logger:          true, // 开启后自动启用 OTel Logs
		},
	}

	conf.WithLoggerConsole(true)
	conf.WithLoggerIgnoreFiles([]string{"internal/data/background_poll.go"})

	db, err := gormx.NewMysql(conf)
	if err != nil {
		panic(err)
	}

	_ = db.DB
}
```

### Postgres

```go
package main

import (
	"github.com/fireflycore/gormx"
)

func main() {
	conf := &gormx.PostgresConfig{
		Config: gormx.Config{
			Type:            1, // PostgreSQL
			Address:         "127.0.0.1:5432",
			Database:        "demo",
			Username:        "postgres",
			Password:        "postgres",
			MaxOpenConnects: 100,
			MaxIdleConnects: 10,
			ConnMaxLifeTime: 600,
			SingularTable:   true,
			PrepareStmt:     true,
			Logger:          true, // 开启后自动启用 OTel Logs
		},
	}

	conf.WithLoggerConsole(true)
	conf.WithLoggerIgnoreFiles([]string{"internal/data/background_poll.go"})

	db, err := gormx.NewPostgres(conf)
	if err != nil {
		panic(err)
	}

	_ = db.DB
}
```

## 配置说明

`gormx.MysqlConfig` 和 `gormx.PostgresConfig` 都嵌入了 `gormx.Config`，可以在业务数据层注册表和 SQL 日志过滤规则。

常用字段：
- Address：MySQL 为 host:port；Postgres 可为 host 或 host:port（未带端口默认 5432）
- Database/Username/Password：连接信息
- MaxOpenConnects/MaxIdleConnects/ConnMaxLifeTime：连接池（ConnMaxLifeTime 单位为秒，<=0 表示不限制）
- TablePrefix/SingularTable：命名策略
- DisableForeignKeyConstraintWhenMigrating：AutoMigrate 时不创建物理外键
- SkipDefaultTransaction：跳过 gorm 默认事务
- PrepareStmt：启用预处理语句缓存
- Logger：启用 SQL 日志（自动上报 OpenTelemetry Logs，配合 WithLoggerConsole 可同时输出到控制台）
- LoggerLevel：SQL 日志级别，沿用 GORM 枚举：`1=Silent`、`2=Error`、`3=Warn`、`4=Info`；未配置或 `0` 保持 `Info`

### 按来源文件过滤 SQL 日志

数据库配置中的 `logger` 和 `logger_level` 控制开关和级别。升级后，Consul 中的旧字段 `logger_ignore_files` 不再生效。请在服务的 `internal/data` 中创建连接前注册文件列表。

```go
postgresConfig.WithTables(tables)
postgresConfig.WithLoggerIgnoreFiles([]string{"internal/data/background_poll.go"})
postgres, err := gormx.NewPostgres(postgresConfig)
```

- 按 SQL 日志 `path` 中的直接调用文件匹配，忽略行号，支持完整路径或按目录段匹配的后缀，兼容 Windows 分隔符。建议使用包含目录的后缀，适配模块缓存和 `-trimpath` 构建。单写文件名会匹配所有同名文件。规则不支持通配符、正则或调用栈匹配。
- 同一文件内的所有普通成功 SQL 都会被过滤，包括查到数据的轮询。将定时查询单独放在一个文件中，可以保留业务读写日志。控制台和 OTel Logs 共用规则，慢 SQL 和错误仍按日志级别输出。过滤不影响 SQL 执行和事务。
- 每次调用都会覆盖原列表。多个来源请合并后一次注册，传入 `nil` 可清空列表。变更在下次创建数据库连接时生效。

### TLS

`Config.Tls` 使用 `github.com/fireflycore/go-utils/tlsx` 的 `TLS` 类型。配置完整的 CA 证书、客户端证书和私钥路径后启用 TLS。

```go
conf := &gormx.PostgresConfig{
	Config: gormx.Config{
		Type:     1, // PostgreSQL
		Address:  "127.0.0.1",
		Database: "demo",
		Username: "postgres",
		Password: "postgres",
		Tls: &tlsx.TLS{
			CaCert:        "/path/to/ca.pem",
			ClientCert:    "/path/to/client.pem",
			ClientCertKey: "/path/to/client.key",
		},
	},
}
```

## SQL 日志与链路关联

应用初始化全局 OTel `LoggerProvider` 并开启 `Config.Logger` 后，gormx 只通过 GORM 的 `Logger.Trace` 上报 SQL 操作日志。关闭 `Config.Logger` 会同时关闭 OTel SQL 日志和控制台 SQL 输出。`WithLoggerConsole(false)` 只关闭控制台。

使用 `db.WithContext(ctx)` 传入请求上下文。若上下文有有效的 Span，日志正文的 `trace_id` 和 `parent_id` 分别记录当前 Trace ID 和当前 Span ID。没有有效 Span 时两者留空。可在 Loki 中按请求的 Trace ID 查找 `log_type=operation` 的记录，查看 `database`、`statement`、`result`、`duration`（微秒）、`rows`（-1 表示未知）和 `path`。

从 v1.1.1 升级时请留意，MySQL 和 PostgreSQL 均已移除 `otelgorm`。原有的 `gorm.*` Span 和连接池指标都不再自动注册。服务可在数据层分别启用下列能力，无需新增连接配置字段。

### SQL 子 Span

需要在 Tempo 时间线上查看请求中各次 SQL 的耗时时，在创建连接前启用子 Span。

```go
cfg.Logger = true
cfg.WithSQLSpan(true)
cfg.WithLoggerIgnoreFiles([]string{"internal/data/background_poll.go"})
```

- `Logger.Trace` 在操作完成后，按 GORM 的开始时间和日志耗时补记一个客户端子 Span。这个时间区间包含 GORM 的处理时间。只有上级 Span 正在记录时才会创建子 Span，后台任务不会自动开启根 Trace。
- SQL 子 Span 和日志共用 `Logger`、`LoggerLevel` 和来源过滤。被忽略的普通成功轮询两者都不产生。慢 SQL 和错误仍按级别保留。没有记录中的上级 Span 时，符合条件的日志照常上报。
- Span 名取常见 SQL 操作名，如 `SELECT` 或 `UPDATE`。以 `WITH`、注释或未知操作开头时统一使用 `SQL`。Span 可记录库名、数据库类型、已知行数和错误类型，省略 SQL 原文、绑定值和错误文本。查询无记录不会标记为数据库故障。
- 日志仍关联调用方的 Span。记录子 Span 时，额外的 `sql_span_id` 可用于区分同一 Trace 中的多次 SQL。

### 连接池指标

服务初始化 OTel `MeterProvider` 后，可为每个 `*sql.DB` 注册一次指标。池名在服务实例内应稳定且唯一。采集只读取本地 `pool.Stats()`，不执行 SQL，与日志开关无关。

```go
pool, err := db.DB()
if err != nil {
    return err
}
defer pool.Close()
reg, err := gormx.RegisterPoolMetrics(pool, "primary")
if err != nil {
    return err
}
defer reg.Unregister()
// 在当前作用域内使用数据库。
```

使用 Wire 时，PostgreSQL 的 provider 可直接返回 `gormx.NewPostgresWithCleanup(cfg, "primary", telemetry.Metrics)`。它返回 `(*gorm.DB, func(), error)`。退出时先注销指标，再关闭连接池。使用此入口时不要再为该池调用 `RegisterPoolMetrics`。

沿用 `go.sql.connections_*` 的 9 个指标名，覆盖连接上限、打开、占用、空闲、等待次数、累计等待时间（纳秒）及三类关闭计数。看板可按 `db.client.connection.pool.name` 区分连接池。

### 身份与参数

- 身份只来自 `WithLogIdentityReader` 显式注入的读取器。未接入时身份为空，gormx 不读取 gRPC metadata 或 token。
- 读取器返回 `logger.LogIdentity`，包含 `UserId`、`AppId`、`TenantId`、`ServiceAppId`、`ServiceInstanceId`。消费方可适配框架的 `service.TrustedLogIdentity(ctx)`。
- 自定义 logger 的 `ParamsFilter` 保留 SQL 占位符。GORM v1.31.1 的 `Raw(...).Scan(...)` 会先使用内部记录器，传给 logger 的 SQL 可能已展开绑定值。SQL 字面量和驱动错误也会按原文记录。处理敏感信息时请先核对实际日志内容。

## 模型基类

`gormx.Table` 使用 uint64 主键，`gormx.TableUUID` 使用数据库生成的 UUIDv7 字符串主键。两者均内置 `DeletedAt`，有效记录的 `deleted_at` 为 0。

在 PostgreSQL 中，若只要求有效记录的业务键唯一，可在业务字段上声明部分唯一索引。这样即使同一秒内多次删除和重建，历史行也能保留，无需重复声明 `DeletedAt`。

```go
type Project struct {
    gormx.TableUUID
    TenantId string `gorm:"type:uuid;uniqueIndex:idx_project_active,where:deleted_at = 0"`
    Code     string `gorm:"uniqueIndex:idx_project_active"`
}
```

已有表需要同步迁移旧唯一索引。若写入使用 `ON CONFLICT` 指定冲突目标，也要核对其列和条件。

### 分页 Scope

```go
import "github.com/fireflycore/gormx/scope"

db = db.Scopes(scope.WithPagination(1, 20))
```

分页规则：
- page 从 1 开始（0 会被修正为 1）
- size 范围为 [5, 100]（小于 5 修正为 5，大于 100 修正为 100）

## 本地事务

将同一 `*tx.Manager` 通过 `wire.Bind(new(tx.Transaction), new(*tx.Manager))` 注入业务用例，仓储和事件运行时继续使用该实例。[事务接入说明](tx/README.md)列出了各个入口的提交边界。

## 语句错误映射

仓储在需要特定业务结果的语句上显式调用[映射函数](error.go)。业务错误定义提供 `Wrap(error, ...Option) *Error` 或 `New(...Option) *Error` 方法，具体返回类型和选项类型由 Go 推断。gormx 不依赖业务错误包。

```go
// 详情必须存在。可选查询可以保留自己的缺行处理。
return gormx.MapRecordNotFound(err, ierror.AppNotFound.Wrap)

// 确认本次唯一约束冲突都对应同一业务含义后使用。
return gormx.MapDuplicateKey(err, ierror.PolicyAlreadyExists.Wrap)

// 带归属条件的更新必须命中至少一行。
return gormx.CheckWrite(result, ierror.AppOwnerMismatch.New)
```

- `MapRecordNotFound` 识别包装过的 `gorm.ErrRecordNotFound`。`MapDuplicateKey` 兼容 `gorm.ErrDuplicatedKey`、PostgreSQL `23505` 和 MySQL `1062`。匹配时把原错误交给 `Wrap`，其他错误直接返回。
- `CheckWrite` 优先返回 `result.Error`，仅在成功执行且 `RowsAffected == 0` 时调用 `New`。幂等删除、空列表和允许无变化的更新无需使用。
- 事务入口返回的提交、回滚错误单独处理。遇到 `tx.ErrCommitUncertain` 时按原业务身份查证提交结果。

## 测试

单元测试、真实 PostgreSQL 的配置与跳过条件见 [test.md](test.md)。缺少基础设施配置时只跳过对应集成用例；已配置的连接或断言失败仍正常报错。
