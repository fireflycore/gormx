# 更新记录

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
