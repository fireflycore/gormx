package gormx

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/fireflycore/gormx/logger"
	gormlogger "gorm.io/gorm/logger"
)

// TestConfiguredSQLLevelAndSourceFilter 验证配置层正确传递级别、总开关和来源规则。
func TestConfiguredSQLLevelAndSourceFilter(t *testing.T) {
	for _, test := range []struct {
		name        string
		level       gormlogger.LogLevel
		ignore      []string
		enabled     bool
		wantEmitted bool
	}{
		{name: "default info", enabled: true, wantEmitted: true},
		{name: "explicit info", level: gormlogger.Info, enabled: true, wantEmitted: true},
		{name: "warn", level: gormlogger.Warn, enabled: true},
		{name: "error", level: gormlogger.Error, enabled: true},
		{name: "silent", level: gormlogger.Silent, enabled: true},
		{name: "disabled", level: gormlogger.Info},
		{name: "source filtered", level: gormlogger.Info, ignore: []string{"gormx/logger_test.go"}, enabled: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			identityReads := 0
			c := &Config{Logger: test.enabled, LoggerLevel: test.level, LoggerIgnoreFiles: test.ignore}
			// 身份读取只发生在构造操作日志时，不依赖外部 OTel 采集端。
			c.WithLogIdentityReader(func(context.Context) logger.LogIdentity {
				identityReads++
				return logger.LogIdentity{}
			})
			NewLogger(c).Trace(context.Background(), time.Now(), func() (string, int64) { return "SELECT ?", 0 }, nil)
			if (identityReads > 0) != test.wantEmitted {
				t.Fatalf("emitted=%t want=%t", identityReads > 0, test.wantEmitted)
			}
		})
	}
	var c PostgresConfig
	if err := json.Unmarshal([]byte(`{"logger":true,"logger_level":4,"logger_ignore_files":["internal/data/recovery.go"]}`), &c); err != nil {
		t.Fatal(err)
	}
	if c.LoggerLevel != gormlogger.Info || len(c.LoggerIgnoreFiles) != 1 {
		t.Fatal("database config did not decode logging options")
	}
}
