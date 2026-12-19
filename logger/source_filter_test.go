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

	"go.opentelemetry.io/otel/log/global"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// TestSourceFileMatching 验证目录边界、不同构建路径和 Windows 分隔符的匹配语义。
func TestSourceFileMatching(t *testing.T) {
	for _, test := range []struct {
		rule, source string
		want         bool
	}{
		{"internal/data/recovery.go", "/build/app/internal/data/recovery.go:325", true},
		{"internal/data/recovery.go", "example.org/service/internal/data/recovery.go:325", true},
		{`internal\data\recovery.go`, `C:\build\app\internal\data\recovery.go:325`, true},
		{"/build/app/recovery.go", "/build/app/recovery.go:12", true},
		{"recovery.go", "/build/app/recovery.go:12", true},
		{"data/recovery.go", "/build/app/metadata/recovery.go:12", false},
		{"internal/data/recovery.go", "/build/app/internal/data/recovery.go.bak:12", false},
		{"/build/app/recovery.go", "/other/build/app/recovery.go:12", false},
		{"", "/build/app/recovery.go:12", false},
		{".", "/build/app/recovery.go:12", false},
		{"/", "/build/app/recovery.go:12", false},
	} {
		t.Run(test.rule+"/"+test.source, func(t *testing.T) {
			l := &logger{ignoreFiles: normalizeIgnoreFiles([]string{test.rule})}
			if got := l.ignoresFile(test.source); got != test.want {
				t.Fatalf("match=%t want=%t", got, test.want)
			}
		})
	}
}

// TestSourceFilterPreservesSlowAndErrorInBothOutputs 验证过滤规则不会掩盖两类诊断输出。
func TestSourceFilterPreservesSlowAndErrorInBothOutputs(t *testing.T) {
	previous := global.GetLoggerProvider()
	t.Cleanup(func() { global.SetLoggerProvider(previous) })
	capture := &captureLogger{}
	global.SetLoggerProvider(captureProvider{logger: capture})
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = writer
	t.Cleanup(func() {
		os.Stdout = stdout
		_ = writer.Close()
		_ = reader.Close()
	})
	rules := []string{"logger/source_filter_test.go"}
	l := NewLogger(Config{Config: gormlogger.Config{LogLevel: gormlogger.Info, SlowThreshold: 200 * time.Millisecond}, Console: true, IgnoreFiles: rules}, nil)
	// 创建后修改调用方切片，不能污染已创建 logger 的过滤规则。
	rules[0] = "another.go"
	for _, active := range []gormlogger.Interface{l, l.LogMode(gormlogger.Info)} {
		active.Trace(context.Background(), time.Now(), func() (string, int64) {
			t.Fatal("filtered SQL was formatted")
			return "", 0
		}, nil)
	}
	if len(capture.records) != 0 {
		t.Fatal("filtered success was remotely reported")
	}
	sql := func() (string, int64) { return "SELECT diagnostic", 0 }
	l.Trace(context.Background(), time.Now().Add(-time.Second), sql, nil)
	l.Trace(context.Background(), time.Now(), sql, errors.New("connection failed"))
	os.Stdout = stdout
	_ = writer.Close()
	output, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if len(capture.records) != 2 || !strings.Contains(string(output), "SLOW SQL") || !strings.Contains(string(output), "connection failed") {
		t.Fatalf("diagnostics missing: records=%d console=%s", len(capture.records), output)
	}
}

// TestSourceFilterThroughGORMAndUnfilteredCaller 验证实际 GORM 调用链按直接文件过滤。
// 不同文件的普通 SQL 仍须输出，且绑定参数不得泄漏。
func TestSourceFilterThroughGORMAndUnfilteredCaller(t *testing.T) {
	previous := global.GetLoggerProvider()
	t.Cleanup(func() { global.SetLoggerProvider(previous) })
	capture := &captureLogger{}
	global.SetLoggerProvider(captureProvider{logger: capture})
	db, err := gorm.Open(postgres.New(postgres.Config{DSN: "host=unused user=test dbname=test"}), &gorm.Config{
		DisableAutomaticPing: true, DryRun: true,
		Logger: NewLogger(Config{Config: gormlogger.Config{LogLevel: gormlogger.Info}, IgnoreFiles: []string{"logger/source_filter_test.go"}}, nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	for range 1000 {
		if err := db.Exec("SELECT ?", "private-value").Error; err != nil {
			t.Fatal(err)
		}
	}
	if len(capture.records) != 0 {
		t.Fatal("GORM source filter did not suppress success")
	}
	if err := unfilteredSourceSQL(db); err != nil {
		t.Fatal(err)
	}
	if len(capture.records) != 1 {
		t.Fatal("SQL from an unfiltered source was suppressed")
	}
	var record OperationLogger
	if err := json.Unmarshal([]byte(capture.records[0].Body().AsString()), &record); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(record.Path, "source_filter_fixture_test.go:") || strings.Contains(record.Statement, "private-value") {
		t.Fatalf("incorrect origin or exposed parameters: %+v", record)
	}
	if capture.spans[0].IsValid() || record.TraceId != "" || record.ParentId != "" {
		t.Fatal("SQL without an active span should have no trace identifiers")
	}
}
