package gormx

import (
	"bytes"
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
			c := &Config{Logger: test.enabled, LoggerLevel: test.level}
			c.WithLoggerIgnoreFiles(test.ignore)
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
}

// 兼容旧连接配置中的多余字段，只有代码注册的来源可以过滤日志。
func TestLoggerIgnoreFilesRegistration(t *testing.T) {
	var c PostgresConfig
	if err := json.Unmarshal([]byte(`{"logger":true,"logger_level":4,"logger_ignore_files":["remote.go"]}`), &c); err != nil {
		t.Fatal(err)
	}
	if !c.Logger || c.LoggerLevel != gormlogger.Info || len(c.loggerIgnoreFiles) != 0 {
		t.Fatal("unexpected log settings from JSON")
	}

	files := []string{"internal/data/poll.go"}
	c.WithLoggerIgnoreFiles(files)
	files[0] = "changed.go"
	if len(c.loggerIgnoreFiles) != 1 || c.loggerIgnoreFiles[0] != "internal/data/poll.go" {
		t.Fatal("registered files changed with caller slice")
	}
	encoded, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encoded, []byte("logger_ignore_files")) || bytes.Contains(encoded, []byte("poll.go")) {
		t.Fatal("registered files leaked into connection config")
	}
	c.WithLoggerIgnoreFiles(nil)
	if len(c.loggerIgnoreFiles) != 0 {
		t.Fatal("nil should clear registered files")
	}
}
