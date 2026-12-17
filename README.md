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
	conf := &gormx.MysqlConf{
		Conf: gormx.Conf{
			Type:            gormx.Mysql,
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
	conf.WithAutoMigrate(true)

	db, err := gormx.NewMysql(conf, []interface{}{})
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
	conf := &gormx.PostgresConf{
		Conf: gormx.Conf{
			Type:            gormx.Postgres,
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
	conf.WithAutoMigrate(true)

	db, err := gormx.NewPostgres(conf, []interface{}{})
	if err != nil {
		panic(err)
	}

	_ = db.DB
}
```

## 配置说明

初始化配置为 gormx.Conf，MySQL/Postgres 的配置结构分别为 gormx.MysqlConf / gormx.PostgresConf（匿名嵌入 Conf）。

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
- LoggerIgnoreFiles：过滤指定来源文件的普通成功 SQL，统一作用于控制台和 OTel；错误和慢 SQL 继续保留

保持 Info，仅过滤后台任务文件的配置示例：

```json
{
  "logger": true,
  "logger_level": 4,
  "logger_ignore_files": ["internal/data/background.go"]
}
```

过滤规则匹配 SQL 日志 `path` 对应的直接来源文件，不含行号；支持完整路径或按路径段匹配的后缀，兼容 Windows 路径分隔符。来源路径由编译时文件标识决定，不相对于运行工作目录解析；绝对路径须与该标识一致，`-trimpath` 构建推荐使用目录后缀规则。优先填写包含目录的路径，单独的文件名会匹配所有同名来源。不支持通配符和正则，不按整个调用栈过滤。GORM 核心及驱动帧会跳过。

同一来源文件内所有普通成功 SQL 都会被过滤，不能按函数区分。若只希望过滤后台查询，应将其集中在独立文件。命中规则时不再格式化普通 SQL 日志或上报 OTel；SQL 执行、链路 span 和事务行为保持原有逻辑。清空列表即可恢复普通日志，配置在创建连接时生效，修改后需重新创建连接或重启服务。

### TLS

当 Conf.Tls 同时配置了 CaCert / ClientCert / ClientCertKey 三个文件路径时启用 TLS，否则视为不启用：

```go
conf := &gormx.PostgresConf{
	Conf: gormx.Conf{
		Type:     gormx.Postgres,
		Address:  "127.0.0.1",
		Database: "demo",
		Username: "postgres",
		Password: "postgres",
		Tls: &gormx.TLS{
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
