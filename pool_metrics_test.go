package gormx

import (
	"context"
	"database/sql"
	"testing"

	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestRegisterPoolMetrics(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer provider.Shutdown(context.Background())
	defer otel.SetMeterProvider(otel.GetMeterProvider())
	otel.SetMeterProvider(provider)

	// sql.Open 只创建池。采集和注销均不应建立数据库连接。
	pool, err := sql.Open("pgx", "host=unused dbname=test")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	pool.SetMaxOpenConns(12)
	reg, err := RegisterPoolMetrics(pool, "primary")
	if err != nil {
		t.Fatal(err)
	}

	var out metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &out); err != nil {
		t.Fatal(err)
	}
	gauges, counters := 0, 0
	var maxOpen int64
	for _, scope := range out.ScopeMetrics {
		for _, m := range scope.Metrics {
			switch data := m.Data.(type) {
			case metricdata.Gauge[int64]:
				gauges++
				if m.Name == "go.sql.connections_max_open" {
					p := data.DataPoints[0]
					name, _ := p.Attributes.Value("db.client.connection.pool.name")
					if name.AsString() != "primary" {
						t.Fatalf("incorrect pool label: %v", name)
					}
					maxOpen = p.Value
				}
			case metricdata.Sum[int64]:
				if data.IsMonotonic {
					counters++
				}
			}
		}
	}
	if gauges != 4 || counters != 5 || maxOpen != 12 || pool.Stats().OpenConnections != 0 {
		t.Fatalf("gauges=%d counters=%d maxOpen=%d", gauges, counters, maxOpen)
	}
	if err := reg.Unregister(); err != nil {
		t.Fatal(err)
	}
	if err := reader.Collect(t.Context(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.ScopeMetrics) != 0 {
		t.Fatal("pool metrics were still collected after unregister")
	}
}
