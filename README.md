## gormx

基于 gorm 的工程化封装，提供：
- MySQL/Postgres 初始化（TLS、连接池、命名策略、可选 AutoMigrate）
- **全量可观测性集成**（OpenTelemetry Logs + Traces）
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
- 同一文件内的所有普通成功 SQL 都会被过滤，包括查到数据的轮询。将定时查询单独放在一个文件中，可以保留业务读写日志。控制台和 OTel Logs 共用规则，慢 SQL 和错误仍按日志级别输出。SQL 执行、事务和链路追踪保持不变。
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

## 可观测性 (Observability)

gormx 已全量集成 OpenTelemetry，无需手动配置插件，只需确保你的应用已初始化全局 OTel Tracer/Logger Provider（例如使用 go-micro 框架）。

### 1. Logs (日志审计)

开启 `Config.Logger = true` 后，gormx 按配置级别和来源文件过滤规则，通过 OTel Logs SDK 上报 SQL 执行记录。
- **Log Type**: `operation`
- **Fields**: `database`, `statement`, `result`, `duration`, `rows`, `trace_id`, `user_id`, `app_id`, `tenant_id` 等。
- **Destination**: 通常发往 OTel Collector -> Loki。

**注意**：
- 必须使用 `db.WithContext(ctx)` 执行 SQL，否则无法提取 TraceID 和 UserID。
- 身份只来自显式注入的 `WithLogIdentityReader`，不读取 gRPC metadata 或 token；未接入时身份为空。
- reader 返回 `logger.LogIdentity`，只包含原有五项身份 `UserId / AppId / TenantId / ServiceAppId / ServiceInstanceId`，由消费方适配框架 `service.TrustedLogIdentity(ctx)`；ORM 不依赖 go-micro 或 LHDHT，不复制完整请求上下文。
- 默认 SQL 绑定参数不展开，数据库错误保留原有诊断文本；身份视图没有 session 或凭证。不承诺自动脱敏 SQL 字面量或驱动错误文本，调用方不能将敏感值拼接到其中。

### 2. Traces (链路追踪)

初始化数据库时，gormx 会自动挂载 `otelgorm` 插件。
- 自动为每个 SQL 操作创建 Span。
- Span 名称格式：`SELECT demo.users`。
- **Destination**: 通常发往 OTel Collector -> Tempo/Jaeger。

**注意**：
- 如果未初始化全局 TracerProvider，插件会自动静默，不会报错。
- 同样需要 `db.WithContext(ctx)` 才能将 SQL Span 正确关联到父 Trace。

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

## 测试

单元测试、真实 PostgreSQL 的配置与跳过条件见 [test.md](test.md)。缺少基础设施配置时只跳过对应集成用例；已配置的连接或断言失败仍正常报错。
