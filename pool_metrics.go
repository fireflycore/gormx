package gormx

import (
	"context"
	"database/sql"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
)

// RegisterPoolMetrics 通过全局 OTel MeterProvider 采集连接池状态。每个池只注册一次，
// name 在服务实例内应唯一且稳定。调用方在关闭连接池前调用返回值的 Unregister。
func RegisterPoolMetrics(pool *sql.DB, name string) (metric.Registration, error) {
	meter := otel.Meter("github.com/fireflycore/gormx")
	maxOpen, err := meter.Int64ObservableGauge("go.sql.connections_max_open")
	if err != nil {
		return nil, err
	}
	open, err := meter.Int64ObservableGauge("go.sql.connections_open")
	if err != nil {
		return nil, err
	}
	inUse, err := meter.Int64ObservableGauge("go.sql.connections_in_use")
	if err != nil {
		return nil, err
	}
	idle, err := meter.Int64ObservableGauge("go.sql.connections_idle")
	if err != nil {
		return nil, err
	}
	waits, err := meter.Int64ObservableCounter("go.sql.connections_wait_count")
	if err != nil {
		return nil, err
	}
	waitTime, err := meter.Int64ObservableCounter("go.sql.connections_wait_duration", metric.WithUnit("nanoseconds"))
	if err != nil {
		return nil, err
	}
	maxIdleClosed, err := meter.Int64ObservableCounter("go.sql.connections_closed_max_idle")
	if err != nil {
		return nil, err
	}
	maxIdleTimeClosed, err := meter.Int64ObservableCounter("go.sql.connections_closed_max_idle_time")
	if err != nil {
		return nil, err
	}
	maxLifetimeClosed, err := meter.Int64ObservableCounter("go.sql.connections_closed_max_lifetime")
	if err != nil {
		return nil, err
	}

	// 一次采集只读取一次本地快照，所有指标共用同一时刻的连接池状态。
	label := metric.WithAttributes(semconv.DBClientConnectionPoolName(name))
	return meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		s := pool.Stats()
		o.ObserveInt64(maxOpen, int64(s.MaxOpenConnections), label)
		o.ObserveInt64(open, int64(s.OpenConnections), label)
		o.ObserveInt64(inUse, int64(s.InUse), label)
		o.ObserveInt64(idle, int64(s.Idle), label)
		o.ObserveInt64(waits, s.WaitCount, label)
		o.ObserveInt64(waitTime, s.WaitDuration.Nanoseconds(), label)
		o.ObserveInt64(maxIdleClosed, s.MaxIdleClosed, label)
		o.ObserveInt64(maxIdleTimeClosed, s.MaxIdleTimeClosed, label)
		o.ObserveInt64(maxLifetimeClosed, s.MaxLifetimeClosed, label)
		return nil
	}, maxOpen, open, inUse, idle, waits, waitTime, maxIdleClosed, maxIdleTimeClosed, maxLifetimeClosed)
}

func poolCleanup(pool *sql.DB, name string, metrics bool) (func(), error) {
	if !metrics {
		return func() { _ = pool.Close() }, nil
	}
	reg, err := RegisterPoolMetrics(pool, name)
	if err != nil {
		return nil, err
	}
	return func() {
		_ = reg.Unregister()
		_ = pool.Close()
	}, nil
}
