# 更新记录

## v1.1.4

- SQL 操作日志改用 `otel.Logger` 获取全局日志记录器，保留请求链路关联、来源过滤和慢 SQL 处理规则。
- 升级至 GORM v1.31.2、PostgreSQL 驱动 v1.6.3、pgx v5.14.0、MySQL 驱动 github.com/go-sql-driver/mysql v1.11.0、OpenTelemetry v1.47.0 和 go-utils v0.3.11。
- 更新共享事务管理器的显式注入示例。GORM 的 `Raw(...).Scan(...)` 仍可能在进入日志记录器前展开绑定参数，涉及敏感信息时请核对实际日志。

## v1.1.3

- 新增 `tx.Transaction`。Wire 可将同一个 `*tx.Manager` 直接注入业务用例、仓储和事件运行时。保留现有 `TxManager` 与 `SavePointManage` 接口。
- 新增 `MapRecordNotFound`、`MapDuplicateKey` 和 `CheckWrite`。仓储选择业务错误，未匹配的错误原样返回。
- `tx.Manager.WithContext` 支持 GORM 链式读写，`Transaction` 支持单仓储多步操作。两者与 `InTx` 复用同库事务，拒绝跨库或过期上下文。
- 新增 `NewPostgresWithCleanup`，按需注册连接池指标，在退出时统一注销并关闭连接池。修复初始化期间自动迁移失败时的连接池泄漏。

## v1.1.2

- MySQL 和 PostgreSQL 移除 `otelgorm`。SQL 操作统一由 GORM 日志入口处理，默认只输出日志。日志新增 `rows`。
- 数据层可通过 `WithSQLSpan(true)` 为已有请求或事件链路记录 SQL 子 Span。子 Span 遵循日志级别和来源过滤，日志可通过 `sql_span_id` 对应到具体操作。
- 连接池指标由自动注册改为显式调用 `RegisterPoolMetrics`，保留 9 个 `go.sql.connections_*` 指标并增加池名标签。升级前请检查相关看板和告警。

## v1.1.1

- 移除数据库配置字段 `Config.LoggerIgnoreFiles`。原有 `logger_ignore_files` 配置请迁移到业务数据层，在建立连接前调用 `WithLoggerIgnoreFiles` 注册。
- 过滤仅作用于控制台和 OTel Logs 的普通成功 SQL，慢 SQL 和错误仍按日志级别输出。

## v1.0.10

- 将 `go-utils` 升级至 `v0.3.10`。
- 更新模型基类说明，补充 PostgreSQL 部分唯一索引示例。软删除时间精度和默认行为保持不变。

## v1.0.9

- SQL 日志增加可配置的 GORM 日志级别，默认保持 Info。
- 支持按来源文件路径过滤普通成功 SQL，控制台与 OTel 统一生效，保留慢 SQL 和错误诊断。

## v1.0.8

- 增加独占物理事务的 `InRootTx` / `InRootTxWithOptions`，拒绝外部活跃事务、跨库句柄及过期事务上下文。
- 用 `ErrCommitUncertain` 标记提交结果未明，保留原始错误，禁止提前执行提交后回调。
- 统一 `SavePointManage`、`InSavePoint`、`IsActiveTx` 命名；未保留旧保存点和活跃事务方法别名。
- 补充事务边界、保存点、退出回滚和真实 PostgreSQL 回归；测试配置与证书可放在库根目录的 `conf/` 或自选目录，方法见 `test.md`。
