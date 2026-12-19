package logger

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/log/embedded"
	"go.opentelemetry.io/otel/log/global"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/metadata"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlog "gorm.io/gorm/logger"
)

// captureLogger 捕获 OTel 日志记录，避免测试依赖外部日志后端。
type captureLogger struct {
	embedded.Logger              // 嵌入 OTel 接口约定，本测试仅实现记录收集与启用判断。
	records         []log.Record // 按写入顺序保存记录，用于核对可信身份、诊断文本与脱敏边界。
	spans           []trace.SpanContext
}

func (l *captureLogger) Emit(ctx context.Context, r log.Record) {
	l.records = append(l.records, r)
	l.spans = append(l.spans, trace.SpanContextFromContext(ctx))
}

func (*captureLogger) Enabled(context.Context, log.EnabledParameters) bool { return true }

// captureProvider 将全局 OTel 日志输出定向到测试捕获器。
type captureProvider struct {
	embedded.LoggerProvider                // 满足 OTel 日志提供器的嵌入接口约定。
	logger                  *captureLogger // 同一测试内接收所有操作日志的捕获器。
}

func (p captureProvider) Logger(string, ...log.LoggerOption) log.Logger { return p.logger }

// TestInjectedIdentityOnlyAndActiveSpan 验证身份只来自读取器，链路取自当前 span，错误保留诊断文本。
func TestInjectedIdentityOnlyAndActiveSpan(t *testing.T) {
	previous := global.GetLoggerProvider()
	// 恢复全局提供器，避免本测试的捕获器影响后续用例。
	t.Cleanup(func() { global.SetLoggerProvider(previous) })
	capture := &captureLogger{}
	global.SetLoggerProvider(captureProvider{logger: capture})
	// 同时伪造新旧身份头和 session；没有可信读取器时仍不得建立日志身份。
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("x-firefly-user-id", "forged", "user-id", "forged", "x-firefly-session", "secret"))
	span := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{2}})
	ctx = trace.ContextWithSpanContext(ctx, span)
	config := Config{Config: gormlog.Config{LogLevel: gormlog.Info}, Database: "test"}
	sql := func() (string, int64) { return "select ?", 1 }
	NewLogger(config, nil).Trace(ctx, time.Now(), sql, nil)
	// 通过接入层回调显式提供五项身份，不让 ORM 依赖具体微服务框架。
	NewLogger(config, func(context.Context) LogIdentity {
		return LogIdentity{UserId: "trusted", AppId: "login-app", TenantId: "tenant",
			ServiceAppId: "local", ServiceInstanceId: "instance"}
	}).Trace(ctx, time.Now(), sql, nil)
	logger := NewLogger(config, nil)
	logger.Trace(ctx, time.Now(), sql, errors.New("unique constraint violated"))
	filter, ok := logger.(interface {
		ParamsFilter(context.Context, string, ...interface{}) (string, []interface{})
	})
	if !ok {
		t.Fatal("missing parameter filter")
	}
	// 参数过滤保留占位符，但不能把绑定的会话值交给 SQL 格式化流程。
	statement, params := filter.ParamsFilter(ctx, "select ?", "secret-session")
	if statement != "select ?" || len(params) != 0 {
		t.Fatal("sql parameters exposed")
	}
	if len(capture.records) != 3 {
		t.Fatal(len(capture.records))
	}
	var anonymous, verified, failed OperationLogger
	if err := json.Unmarshal([]byte(capture.records[0].Body().AsString()), &anonymous); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(capture.records[1].Body().AsString()), &verified); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(capture.records[2].Body().AsString()), &failed); err != nil {
		t.Fatal(err)
	}
	if anonymous.UserId != "" || verified.UserId != "trusted" || verified.AppId != "login-app" || verified.ServiceAppId != "local" ||
		verified.TenantId != "tenant" || verified.ServiceInstanceId != "instance" || verified.Path == "" {
		t.Fatal(verified)
	}
	// 日志正文和传给 OTel 的上下文都应关联调用方的活动 span。
	for i, record := range []OperationLogger{anonymous, verified, failed} {
		if !capture.spans[i].Equal(span) || record.TraceId != span.TraceID().String() || record.ParentId != span.SpanID().String() {
			t.Fatalf("log %d lost the active span", i)
		}
	}
	// 错误不能统一写成 error 字符串，约束冲突等诊断信息必须保留。
	if failed.Result != "unique constraint violated" {
		t.Fatalf("database error details lost: %q", failed.Result)
	}
	var fields map[string]any
	if err := json.Unmarshal([]byte(capture.records[1].Body().AsString()), &fields); err != nil {
		t.Fatal(err)
	}
	// SQL 日志不扩展请求入口、上一跳信息、session 或废弃身份集合。
	for _, key := range []string{"service_method", "service_path", "invoke_app_id", "invoke_method", "invoke_path", "session", "org_ids", "role_ids"} {
		if _, ok := fields[key]; ok {
			t.Fatalf("unexpected SQL log field: %s", key)
		}
	}
	for _, r := range capture.records {
		if strings.Contains(r.Body().AsString(), "secret") || strings.Contains(r.Body().AsString(), "forged") {
			t.Fatal("raw metadata logged")
		}
	}
}

// TestConsoleTracePreservesErrorDetails 验证控制台与结构化日志一样保留数据库错误原文。
func TestConsoleTracePreservesErrorDetails(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	// 临时捕获标准输出，并在任何退出路径恢复输出和关闭管道。
	previous := os.Stdout
	t.Cleanup(func() {
		os.Stdout = previous
		_ = writer.Close()
		_ = reader.Close()
	})
	os.Stdout = writer
	NewLogger(Config{Console: true, Config: gormlog.Config{LogLevel: gormlog.Error}}, nil).Trace(
		context.Background(), time.Now(), func() (string, int64) { return "select missing", 0 }, errors.New("column missing does not exist"))
	os.Stdout = previous
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	output, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(output), "column missing does not exist") {
		t.Fatalf("console error details lost: %s", output)
	}
}

// TestGORMFiltersBoundParameters 验证真实 GORM 日志调用链不会展开绑定参数，而非仅直接调用过滤器。
func TestGORMFiltersBoundParameters(t *testing.T) {
	previous := global.GetLoggerProvider()
	t.Cleanup(func() { global.SetLoggerProvider(previous) })
	capture := &captureLogger{}
	global.SetLoggerProvider(captureProvider{logger: capture})
	// DryRun 执行 GORM 的 Trace/ParamsFilter 路径；关闭自动探活，不连接真实数据库。
	db, err := gorm.Open(postgres.New(postgres.Config{DSN: "host=unused user=test dbname=test"}), &gorm.Config{
		DisableAutomaticPing: true, DryRun: true,
		Logger: NewLogger(Config{Config: gormlog.Config{LogLevel: gormlog.Info}}, nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	if err := db.Exec("select ?", "secret-session").Error; err != nil {
		t.Fatal(err)
	}
	if len(capture.records) != 1 || strings.Contains(capture.records[0].Body().AsString(), "secret") {
		t.Fatal("GORM logged bound parameters")
	}
}
