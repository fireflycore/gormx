# 测试

在本库根目录运行单元测试：

```bash
go test -race -count=1 ./...
```

普通测试覆盖 SQL 日志级别、来源文件过滤、控制台与 OTel 输出一致性、慢 SQL 和错误保留。使用内存采集器验证 SQL 子 Span 的父子关系、时间和日志关联，以及连接池指标的注册与注销，无需外部采集端或数据库。可用 `go test -trimpath -race ./...` 验证裁剪构建路径后的匹配。

## PostgreSQL 集成测试

1. 复制配置示例，填写自己的数据库地址、账号和两个不同的测试库名：

```bash
cp conf/test.example.json conf/test.json
```

2. 如需 TLS，把证书放在库内，例如：

```text
gormx/
  conf/
    test.json
    certs/postgres/
      ca.pem
      client.pem
      client-key.pem
```

`postgres.tls` 中的路径相对 `test.json` 所在目录。文件名与目录可以自行安排，只要配置路径正确。不使用 TLS 的测试环境删除 `tls` 字段。

3. 运行：

```bash
go test -tags=integration -race -count=1 -v ./tx
```

配置格式见 [conf/test.example.json](conf/test.example.json)。用例验证提交、回滚、保存点、AfterCommit 和跨库误用，需要两个不同数据库、测试表建删及读写权限，PostgreSQL 需支持 `uuidv7()`。测试只创建并清理本轮的 `it_gormx_tx_*` 表。

配置也可放在其他目录，例如：

```bash
TEST_CONFIG=config/test.json go test -tags=integration -race -count=1 -v ./tx
```

`TEST_CONFIG` 的相对路径以库根目录为准，证书路径仍相对配置文件。默认配置不存在或未提供所需数据库字段时，集成用例显示 `SKIP`；已提供的文件格式、证书、连接或断言错误会失败。普通单元测试照常执行。真实配置和证书目录已加入 `.gitignore`。
