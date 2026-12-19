package logger

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.opentelemetry.io/otel/trace"
	gormlogger "gorm.io/gorm/logger"
)

// GORM 在执行后调用 Trace。用它提供的时间区间补记子 Span，避免将日志开销计入 SQL。
// 没有正在记录的上级 Span 时跳过，后台任务不会凭空产生根 Trace。
func (l *logger) recordSQLSpan(ctx context.Context, begin, end time.Time, statement string, rows int64, err error) string {
	parent := trace.SpanFromContext(ctx)
	if !parent.IsRecording() {
		return ""
	}

	op := sqlOperation(statement)
	tracer := parent.TracerProvider().Tracer("github.com/fireflycore/gormx")
	_, span := tracer.Start(ctx, op, trace.WithSpanKind(trace.SpanKindClient), trace.WithTimestamp(begin))
	defer span.End(trace.WithTimestamp(end))
	if !span.IsRecording() {
		return ""
	}

	if op != "SQL" {
		span.SetAttributes(semconv.DBOperationName(op))
	}
	if l.database != "" {
		span.SetAttributes(semconv.DBNamespace(l.database))
	}
	switch l.databaseType {
	case 1:
		span.SetAttributes(semconv.DBSystemNamePostgreSQL)
	case 4:
		span.SetAttributes(semconv.DBSystemNameMySQL)
	}
	if rows >= 0 {
		span.SetAttributes(attribute.Int64("db.rows_affected", rows))
	}
	// 保留正常的空结果语义。错误原文可能包含参数，只在日志口输出。
	if err != nil && !errors.Is(err, gormlogger.ErrRecordNotFound) && !errors.Is(err, sql.ErrNoRows) &&
		!errors.Is(err, driver.ErrSkip) && !errors.Is(err, io.EOF) {
		span.SetStatus(codes.Error, "")
		span.SetAttributes(semconv.ErrorTypeKey.String(fmt.Sprintf("%T", err)))
	}
	return span.SpanContext().SpanID().String()
}

// 只返回固定操作名。含注释、CTE 或未知前缀的语句统一归为 SQL，避免将原文带入追踪。
func sqlOperation(statement string) string {
	for word := range strings.FieldsSeq(statement) {
		if len(word) > 8 {
			break
		}
		switch op := strings.ToUpper(word); op {
		case "SELECT", "INSERT", "UPDATE", "DELETE", "CREATE", "ALTER", "DROP", "TRUNCATE", "MERGE", "REPLACE":
			return op
		}
		break
	}
	return "SQL"
}
