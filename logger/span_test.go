package logger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/log/global"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	gormlogger "gorm.io/gorm/logger"
)

func TestSQLSpanFollowsLogFilter(t *testing.T) {
	previous := global.GetLoggerProvider()
	t.Cleanup(func() { global.SetLoggerProvider(previous) })
	logs := &captureLogger{}
	global.SetLoggerProvider(captureProvider{logger: logs})
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer tp.Shutdown(context.Background())
	ctx, parent := tp.Tracer("test").Start(t.Context(), "request")
	defer parent.End()

	cfg := Config{
		Config:   gormlogger.Config{LogLevel: gormlogger.Info, SlowThreshold: time.Second},
		Database: "app", DatabaseType: 1, SQLSpan: true,
		IgnoreFiles: []string{"logger/span_test.go"},
	}
	l := NewLogger(cfg, nil)
	l.Trace(ctx, time.Now(), func() (string, int64) {
		t.Fatal("filtered SQL was formatted")
		return "", 0
	}, nil)
	if len(recorder.Started()) != 1 || len(logs.records) != 0 {
		t.Fatal("filtered SQL created a span or a log")
	}

	// 同一来源的慢 SQL 和错误都要通过，不能把绑定值或错误详情复制进 Trace。
	begin := time.Now().Add(-2 * time.Second)
	l.Trace(ctx, begin, func() (string, int64) { return "  select 'private-value'", 0 }, nil)
	l.Trace(ctx, time.Now(), func() (string, int64) { return "UPDATE demo SET x = ?", -1 }, errors.New("private-error"))
	cfg.IgnoreFiles = nil
	cfg.DatabaseType = 4
	NewLogger(cfg, nil).Trace(ctx, time.Now(), func() (string, int64) { return "INSERT INTO demo VALUES (?)", 3 }, nil)
	spans := recorder.Ended()
	if len(spans) != 3 || len(logs.records) != 3 || !parent.IsRecording() {
		t.Fatalf("spans=%d logs=%d parent recording=%v", len(spans), len(logs.records), parent.IsRecording())
	}
	for i, name := range []string{"SELECT", "UPDATE", "INSERT"} {
		s, r := spans[i], logs.records[i]
		var body OperationLogger
		if err := json.Unmarshal([]byte(r.Body().AsString()), &body); err != nil {
			t.Fatal(err)
		}
		if s.Name() != name || s.SpanKind() != trace.SpanKindClient || !s.Parent().Equal(parent.SpanContext()) ||
			s.SpanContext().TraceID() != parent.SpanContext().TraceID() || !logs.spans[i].Equal(parent.SpanContext()) ||
			body.ParentId != s.Parent().SpanID().String() || body.SQLSpanId != s.SpanContext().SpanID().String() {
			t.Fatalf("incorrect SQL span or log association for %s", name)
		}
		if !s.EndTime().Equal(r.Timestamp()) || s.EndTime().Sub(s.StartTime()).Microseconds() != int64(body.Duration) {
			t.Fatalf("SQL span and log disagree on timing for %s", name)
		}
		attrs := attribute.NewSet(s.Attributes()...)
		system, _ := attrs.Value("db.system.name")
		namespace, _ := attrs.Value("db.namespace")
		rows, known := attrs.Value("db.rows_affected")
		if system.AsString() != []string{"postgresql", "postgresql", "mysql"}[i] || namespace.AsString() != "app" ||
			body.Rows != []int64{0, -1, 3}[i] || known != (body.Rows >= 0) || (known && rows.AsInt64() != body.Rows) {
			t.Fatalf("incorrect SQL attributes for %s: %v", name, s.Attributes())
		}
		if (s.Status().Code == codes.Error) != (i == 1) || strings.Contains(fmt.Sprint(s.Attributes(), s.Status(), s.Events()), "private-") {
			t.Fatalf("incorrect status or exposed SQL details for %s", name)
		}
	}
	if !spans[0].StartTime().Equal(begin) {
		t.Fatal("SQL span did not use GORM start time")
	}
}

func TestSQLSpanRequiresRecordingParent(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer tp.Shutdown(context.Background())
	ctx, parent := tp.Tracer("test").Start(t.Context(), "request")
	cfg := Config{Config: gormlogger.Config{LogLevel: gormlogger.Info}, SQLSpan: true}
	l := NewLogger(cfg, nil)
	query := func() (string, int64) { return "WITH private_value AS (...) SELECT ...", 0 }
	l.Trace(ctx, time.Now(), query, gormlogger.ErrRecordNotFound)
	parent.End()
	l.Trace(ctx, time.Now(), query, nil)
	l.Trace(t.Context(), time.Now(), query, nil)
	l.Trace(trace.ContextWithRemoteSpanContext(t.Context(), parent.SpanContext()), time.Now(), query, nil)
	spans := recorder.Ended()
	if len(spans) != 2 || spans[0].Name() != "SQL" || spans[0].Status().Code == codes.Error {
		t.Fatal("unexpected root span, SQL name, or record-not-found status")
	}
}
