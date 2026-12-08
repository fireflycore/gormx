# 本地事务与 AfterCommit

`gormx/tx` 管理单个数据库的本地事务，不依赖事件库。组合根为根 `*gorm.DB` 创建 `Manager`，业务层依赖 `TxManager`，数据层通过 `DBProvider` 取句柄。

```go
manager, err := tx.NewManager(db)
if err != nil {
    return err
}

return manager.InTx(ctx, func(txCtx context.Context) error {
    handle, err := manager.TxDB(txCtx)
    if err != nil {
        return err
    }
    if err := handle.Exec("UPDATE items SET status = ? WHERE id = ?", "ready", id).Error; err != nil {
        return err
    }
    manager.AfterCommit(txCtx, func(context.Context) {
        // 只做快速通知；例如向容量为 1 的 channel 非阻塞发送唤醒信号。
        select {
        case wakeup <- struct{}{}:
        default:
        }
    })
    return nil
})
```

示例中的 `db`、`ctx`、`id` 和 `wakeup` 由调用方提供；导入 `context` 与 `github.com/fireflycore/gormx/tx`。

## 事务边界

- `DB(ctx)` 在无事务时返回根连接；遇到跨库或已过期的事务 Context 则报错。必须在事务内写入的路径使用 `TxDB(ctx)`，缺少事务也会报错。
- 同库嵌套复用一个物理事务。内层返回错误、发生 panic，或申请冲突的 `sql.TxOptions`，都会使事务变成 rollback-only；即使外层吞错，最终仍回滚。
- 需要回滚局部业务后继续写入失败结果时，使用具体 `Manager.InSavepoint(txCtx, fn)` 建立受控子作用域（`v1.0.7` 新增）。数据库须支持 SQL 保存点；`fn` 内统一使用传入的子 Context。子作用域的业务写、嵌套 `InTx` rollback-only 和提交回调一起回滚，成功时只把回调合并到父作用域，根事务提交后才执行。父事务已有的 rollback-only 保留；保存点操作失败或 panic 仍阻止父事务提交。同一物理事务上的保存点和其他操作须串行执行。
- 跨库访问直接拒绝，不开启第二个本地事务，也不回退默认连接。标准连接池按底层 `*sql.DB` 识别；无法暴露连接池的自定义适配器使用 Manager 独立身份，需复用同一个 Manager。
- 回调结束即废止事务 Context，提交、回滚及 panic 后均不能复用。事务内启动的工作必须在回调返回前结束，不向后台任务传递事务 Context 或事务句柄。
- `AfterCommit` 只在最外层提交成功后按注册顺序同步执行。回调和 panic 上报器的 panic 被隔离，后续钩子继续执行；数据库已提交的结果不会因此变成失败。
- 钩子收到保留外层 Context 值、去除取消信号的 Context，不含旧事务。钩子应执行快速、非阻塞通知；需要 I/O 时自行设置超时。
- `RegisterAfterCommit` 返回注册错误；接口上的 `AfterCommit` 通过拒绝观察器报告错误。无事务、跨库或已结束时均不执行回调。

## 验证

在 `gormx/` 根目录执行，不启动本地基础设施：

```bash
go test -race -count=1 ./...
go vet ./...
```

真实 PostgreSQL 测试通过 `integration` 标签显式运行，创建独立命名的测试表并在结束时清理。两个数据库必须不同，账号需有测试表 DDL 和读写权限。地址、库名及客户端证书目录按已交接的测试环境设置：

```bash
export FIREFLY_IT_PG_ADDR=192.168.1.100:10112
export FIREFLY_IT_PG_DB=firefly_event_it
export FIREFLY_IT_PG_SECONDARY_DB=firefly_event_it_b
export FIREFLY_IT_PG_CERT_DIR=/opt/certs/postgres

# 账号与密码由本机私有测试配置注入，不写入仓库。
: "${FIREFLY_IT_PG_USER:?请先注入测试数据库账号}"
: "${FIREFLY_IT_PG_PASSWORD:?请先注入测试数据库密码}"
export FIREFLY_IT_PG_USER FIREFLY_IT_PG_PASSWORD

go test -tags=integration -count=1 -v -run '^TestRemotePostgreSQLTxInvariants$' ./tx
```

证书目录默认读取 `ca.pem`、`client.pem`、`client-key.pem`；可通过 `FIREFLY_IT_PG_CA_CERT`、`FIREFLY_IT_PG_CLIENT_CERT`、`FIREFLY_IT_PG_CLIENT_KEY` 分别指定。也可使用成对的 `FIREFLY_IT_PG_DSN` / `FIREFLY_IT_PG_SECONDARY_DSN` 替代地址、库名及账号字段，证书仍单独配置。

普通单元测试不依赖远端；显式运行集成测试但缺少配置时直接失败，不跳过或回退本机。
