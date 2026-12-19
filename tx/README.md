# 本地事务与 AfterCommit

`gormx/tx` 管理单个数据库的本地事务，不依赖事件库。组合根为根 `*gorm.DB` 创建 `Manager`，业务用例依赖 `tx.Transaction`，数据层通过 `DBProvider` 取句柄。

事件消费、隔离结果回调与事务参与方接入使用完整的 `SavePointManage`。同一数据库的组合根复用应用 Manager，使业务、执行结果和待发回执共享根提交边界；执行尝试的领取、失败留痕可由接入层通过独立 `InRootTx` 持久化。每个根事务结束后再报告外部处理结果。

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

## 仓储接入

同一连接池只需创建一次 `*tx.Manager`，供仓储和事件运行时共用。需要编排多个仓储时，在业务服务的数据层注册以下两个 Wire 构造函数，用例通过 `tx.Transaction` 接收同一实例。

```go
func NewTxManager(db *gorm.DB) (*tx.Manager, error) {
    return tx.NewManager(db)
}

func NewTransaction(manager *tx.Manager) tx.Transaction {
    return manager
}
```

`tx.Transaction` 提供 `InTx`、`InRootTx`、`InRootTxWithOptions` 和 `RegisterAfterCommit`。业务层只传递上下文，无需接触 GORM 句柄。已有的 `TxManager` 与 `SavePointManage` 接口保持兼容。

| 需求 | 入口 |
| --- | --- |
| 单次查询或写入 | `manager.WithContext(ctx).Where(...).Take(&row).Error`。跨库和过期上下文返回带原始错误的独立会话，不执行 SQL |
| 单仓储多步操作 | `manager.Transaction(ctx, func(db *gorm.DB) error { ... })`。所有 SQL 使用回调传入的句柄。内部使用 `InTx`，已有事务时复用，不自动创建保存点 |
| 跨仓储操作 | `manager.InTx(ctx, fn)`。把回调的 `txCtx` 传给每个仓储 |
| 必须处于事务内的操作 | `manager.TxDB(ctx)`。先检查返回的错误，再加锁或写入 |

`WithContext` 适配 GORM 链式语句。需要开启事务时直接使用 Manager 的事务入口，让上下文检查发生在 `Begin` 之前。需要局部回滚和撤销回调时显式使用 `InSavePoint`。

## 事务边界

- `DB(ctx)` 在无事务时返回根连接；遇到跨库或已过期的事务 Context 则报错。必须在事务内写入的路径使用 `TxDB(ctx)`，缺少事务也会报错。
- `IsActiveTx(ctx)` 只查询当前 Context 是否携带本 Manager 的活跃事务；需要获取句柄及具体拒绝原因时使用 `TxDB(ctx)`。
- `InRootTx(ctx, fn)` 强制建立独立根物理事务：若 `ctx` 已携带同库活跃事务则返回 `ErrExternalTxActive`，跨库返回 `ErrDBMismatch`，过期返回 `ErrTxExpired`。供事件消费与事务参与方入口保证独占提交边界，禁止在外部活跃事务中提前对外报告成功。
- 同库嵌套 `InTx` 复用一个物理事务。内层返回错误、发生 panic，或申请冲突的 `sql.TxOptions`，都会使事务变成 rollback-only；即使外层吞错，最终仍回滚。
- 需要回滚局部业务后继续写入确定性拒绝结果时，使用 `SavePointManage.InSavePoint(txCtx, fn)` 建立受控子作用域。数据库须支持 SQL 保存点；`fn` 内统一使用传入的子 Context。子作用域的业务写、嵌套 `InTx` rollback-only 和提交回调一起回滚，成功时只把回调合并到父作用域，根事务提交后才执行。父事务已有的 rollback-only 保留；保存点操作失败、panic 或 `runtime.Goexit` 仍阻止父事务提交。同一物理事务上的保存点和其他操作须串行执行。
- 根事务 `Commit()` 返回错误时，封装为 `ErrCommitUncertain`（可通过 `tx.IsCommitUncertain(err)` 判定，同时保留底层驱动错误），绝不触发 `AfterCommit`，也不声称数据库一定未提交；调用方应按原幂等身份查证或重试。
- 跨库访问直接拒绝，不开启第二个本地事务，也不回退默认连接。标准连接池按底层 `*sql.DB` 识别；无法暴露连接池的自定义适配器使用 Manager 独立身份，需复用同一个 Manager。
- 回调结束即废止事务 Context，提交、回滚、panic 及 `runtime.Goexit` 后均不能复用。事务内启动的工作必须在回调返回前结束，不向后台任务传递事务 Context 或事务句柄。
- `AfterCommit` 只在最外层提交成功后按注册顺序同步执行。回调、panic 上报器及拒绝上报器的 panic 均被隔离，后续钩子继续执行；数据库已提交的结果不会因此变成失败。
- 钩子收到保留外层 Context 值、去除取消信号的 Context，不含旧事务。钩子应执行快速、非阻塞通知；需要 I/O 时自行设置超时。
- `RegisterAfterCommit` 返回注册错误；接口上的 `AfterCommit` 通过拒绝观察器报告错误。无事务、跨库或已结束时均不执行回调。
- 最小可编译示例见 [example_test.go](example_test.go)（展示原子写入、嵌套拒绝、保存点局部拒绝并记录结果及提交后非阻塞唤醒）。

## 验证

在 gormx 仓库根目录运行普通测试，不连接外部基础设施：

```bash
go test -race -count=1 ./...
go vet ./...
```

真实 PostgreSQL 回归通过 `integration` 标签启用：

```bash
go test -tags=integration -race -count=1 -v ./tx
```

测试方在本库放置连接配置和证书，目录示例、双数据库及运行方法见 [test.md](../test.md)。缺少必需配置时对应用例显示 SKIP；已提供的 DSN/证书无效、连接或断言失败时仍失败，不将跳过当作真实链路通过。
