package logger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/log/global"
	"go.opentelemetry.io/otel/trace"
	loger "gorm.io/gorm/logger"
)

const (
	// ResultSuccess 表示成功执行 SQL 的结果标记
	ResultSuccess = "success"
)

// OperationLogger 表示 SQL 操作日志，不复制完整请求上下文或身份凭证。
type OperationLogger struct {
	// Database 是当前连接使用的数据库名称。
	Database string `json:"database"`
	// Statement 是 GORM 回调提供的 SQL 文本；绑定参数不展开，但不清理已拼入的字面量。
	Statement string `json:"statement"`
	// Result 保留成功标记、慢 SQL 提示或数据库错误原文，不统一替换为固定错误字符串。
	Result string `json:"result"`
	// Path 是调用栈定位的代码文件与行号，不是 HTTP 或 gRPC 入口路径。
	Path string `json:"path"`

	// Duration 是 SQL 执行耗时，单位为微秒。
	Duration uint64 `json:"duration"`

	// Level 使用既有数值约定：1 为信息、2 为警告、3 为错误，0 表示其他级别。
	Level uint32 `json:"level"`
	// Type 是数据库类型枚举，不是日志类型或请求主体类型。
	Type uint32 `json:"type"`

	// TraceId 来自执行 SQL 时上下文中的有效 OTel span。
	TraceId string `json:"trace_id"`
	// ParentId 沿用既有日志字段名，实际记录当前 span Id，不解析其父 span。
	ParentId string `json:"parent_id"`

	// UserId 是可信读取器提供的用户标识，无用户身份时为空。
	UserId string `json:"user_id"`
	// AppId 是用户登录应用，不表示当前服务或上一跳服务。
	AppId string `json:"app_id"`
	// TenantId 是用户租户，不从请求头或服务主体推断。
	TenantId string `json:"tenant_id"`

	// ServiceAppId 是框架接入层提供的本地服务应用标识。
	ServiceAppId string `json:"service_app_id"`
	// ServiceInstanceId 是框架接入层提供的本地服务实例标识。
	ServiceInstanceId string `json:"service_instance_id"`
}

// LogIdentity 是框架接入层提供的最小可信身份投影，不含 session、凭证或请求入口。
// ORM 不负责验证身份，也不从原始 metadata 建立或补齐身份。
type LogIdentity struct {
	// UserId 是已验证的用户标识，没有用户上下文时为空。
	UserId string `json:"user_id"`
	// AppId 是用户登录应用，不是服务调用主体应用。
	AppId string `json:"app_id"`
	// TenantId 是用户上下文所属租户，不要求与服务主体租户一致。
	TenantId string `json:"tenant_id"`
	// ServiceAppId 来自当前服务的本地配置。
	ServiceAppId string `json:"service_app_id"`
	// ServiceInstanceId 来自当前服务实例的本地配置。
	ServiceInstanceId string `json:"service_instance_id"`
}

// LogIdentityReader 从 SQL 执行上下文读取框架已验证的身份，由消费方显式适配。
// 未提供读取器时身份保持为空，不回退到原始 token、请求头或 metadata。
type LogIdentityReader func(context.Context) LogIdentity

// Config 为自定义 gorm logger 的配置
type Config struct {
	// Config 复用 gorm 内置 logger.Config（包含 SlowThreshold/LogLevel/Colorful 等）
	loger.Config

	// Console 只控制控制台输出，不关闭符合日志级别的 OTel SQL 日志。
	Console bool
	// Database 是 SQL 日志使用的数据库名称。
	Database string
	// DatabaseType 是与连接配置一致的数据库类型枚举。
	DatabaseType uint32
	// IgnoreFiles 过滤直接来源文件的普通成功 SQL，支持完整路径或路径段后缀。
	// 构造时复制规则；慢 SQL 和错误不走来源过滤，避免隐藏数据库诊断。
	IgnoreFiles []string
}

// NewLogger 构造 GORM 日志实现，支持控制台与 OTel 输出，并保留显式注入的身份读取器。
func NewLogger(config Config, identityReader LogIdentityReader) loger.Interface {
	// 定义各级别日志输出模板（可选彩色）
	var (
		infoStr      = "[%s] [info] [Database:%s]\n%s\n%s"
		warnStr      = "[%s] [warn] [Database:%s]\n%s\n%s"
		errStr       = "[%s] [error] [Database:%s]\n%s\n%s"
		traceStr     = "[%s] [info] [Database:%s] [Rows:%v] [Duration:%.3fms] [Path:%s]\n%s"
		traceWarnStr = "[%s] [warn] [Database:%s] [Rows:%v] [Duration:%.3fms]	[Path:%s]\n%s\n%s"
		traceErrStr  = "[%s] [error] [Database:%s] [Rows:%v] [Duration:%.3fms] [Path:%s]\n%s\n%s"
	)

	// 若开启彩色输出，则替换模板为 gorm logger 预置的 ANSI 颜色字符串
	if config.Colorful {
		// 普通日志模板依次填入时间、数据库、调用位置与消息，级别文本已写入模板。
		infoStr = loger.BlueBold + "[%s] " + loger.BlueBold + "[info] " + loger.BlueBold + "[Database:%s]\n" + loger.Green + "%s\n" + loger.Reset + "%s"
		warnStr = loger.YellowBold + "[%s] " + loger.YellowBold + "[warn] " + loger.BlueBold + "[Database:%s]\n" + loger.Green + "%s\n" + loger.Yellow + "%s\n" + loger.Reset
		errStr = loger.RedBold + "[%s] " + loger.RedBold + "[error] " + loger.BlueBold + "[Database:%s]\n" + loger.Green + "%s\n" + loger.Red + "%s\n" + loger.Reset

		// SQL 模板依次填入时间、数据库、行数、毫秒耗时、调用位置与 SQL。
		traceStr = loger.BlueBold + "[%s] " + loger.BlueBold + "[info] " + loger.BlueBold + "[Database:%s] " + loger.YellowBold + "[Rows:%v]" + loger.Yellow + " [Duration:%.3fms]" + loger.Green + " [Path:%s]\n" + loger.Reset + "%s"
		// 慢 SQL 模板在 SQL 前增加慢查询阈值提示。
		traceWarnStr = loger.YellowBold + "[%s] " + loger.YellowBold + "[warn] " + loger.BlueBold + "[Database:%s] " + loger.YellowBold + "[Rows:%v]" + loger.Yellow + " [Duration:%.3fms]" + loger.Green + " [Path:%s]\n" + loger.Yellow + "%s\n" + loger.Reset + "%s"
		// 错误模板在 SQL 前保留数据库原始错误，避免丢失诊断信息。
		traceErrStr = loger.RedBold + "[%s] " + loger.RedBold + "[error] " + loger.BlueBold + "[Database:%s] " + loger.YellowBold + "[Rows:%v]" + loger.Yellow + " [Duration:%.3fms]" + loger.Green + " [Path:%s]\n" + loger.Red + "%s\n" + loger.Reset + "%s"
	}

	// 返回实现 loger.Interface 的 logger 实例
	return &logger{
		// 复用 gorm logger 配置
		Config: config.Config,
		// 保存各级别输出模板
		infoStr:      infoStr,
		warnStr:      warnStr,
		errStr:       errStr,
		traceStr:     traceStr,
		traceWarnStr: traceWarnStr,
		traceErrStr:  traceErrStr,
		// console 控制是否输出到控制台
		console: config.Console,
		// database 记录库名便于聚合检索
		database: config.Database,
		// databaseType 记录库类型便于聚合检索
		databaseType: config.DatabaseType,
		// identityReader 只保存接入层提供的回调，不在构造时读取请求身份。
		identityReader: identityReader,
		// ignoreFiles 在初始化后只读，避免配置切片被外部修改。
		ignoreFiles: normalizeIgnoreFiles(config.IgnoreFiles),
	}
}

// logger 为内部实现，满足 gorm 的 logger.Interface
type logger struct {
	// Config 为 gorm logger 配置（嵌入以复用字段）
	loger.Config
	// infoStr/warnStr/errStr 为普通日志模板
	infoStr, warnStr, errStr string
	// traceStr/traceErrStr/traceWarnStr 为 SQL Trace 日志模板
	traceStr, traceErrStr, traceWarnStr string
	// database 为库名
	database string
	// databaseType 为库类型
	databaseType uint32
	// console 控制台输出开关
	console bool
	// identityReader 从每次 SQL 的上下文读取五项可信身份，避免跨请求缓存身份。
	identityReader LogIdentityReader
	// ignoreFiles 为规范化后的来源规则，只在普通成功 SQL 分支中读取。
	ignoreFiles []string
}

// LogMode 设置日志级别，返回一个新的 logger（符合 gorm 约定）
func (l *logger) LogMode(level loger.LogLevel) loger.Interface {
	// 复制一份，避免修改原实例带来的并发问题
	newLogger := *l
	// 更新日志级别
	newLogger.LogLevel = level
	// 返回新实例
	return &newLogger
}

// ParamsFilter 保留 SQL 占位符，不将绑定参数展开到日志，避免带出 token、session 等敏感值。
// 此处不改写 SQL 字面量或驱动错误文本，调用方仍不能将敏感值直接拼入其中。
func (l *logger) ParamsFilter(_ context.Context, sql string, _ ...interface{}) (string, []interface{}) {
	return sql, nil
}

// Info 输出 info 日志（受 LogLevel 与 console 开关控制）
func (l *logger) Info(_ context.Context, msg string, data ...interface{}) {
	// 仅当启用控制台输出且 LogLevel 允许时才输出
	if l.console && l.LogLevel >= loger.Info {
		date := time.Now().Format(time.DateTime)
		file := fileWithLineNum()
		// msg 和 data 组合成完整消息
		fullMsg := fmt.Sprintf(msg, data...)
		// 输出到标准输出: date, db, file, msg
		fmt.Printf(l.infoStr+"\n", date, l.database, file, fullMsg)
	}
}

// Warn 输出 warn 日志（受 LogLevel 与 console 开关控制）
func (l *logger) Warn(_ context.Context, msg string, data ...interface{}) {
	// 仅当启用控制台输出且 LogLevel 允许时才输出
	if l.console && l.LogLevel >= loger.Warn {
		date := time.Now().Format(time.DateTime)
		file := fileWithLineNum()
		fullMsg := fmt.Sprintf(msg, data...)
		// 输出到标准输出: date, db, file, msg
		fmt.Printf(l.warnStr+"\n", date, l.database, file, fullMsg)
	}
}

// Error 输出 error 日志（受 LogLevel 与 console 开关控制）
func (l *logger) Error(_ context.Context, msg string, data ...interface{}) {
	// 仅当启用控制台输出且 LogLevel 允许时才输出
	if l.console && l.LogLevel >= loger.Error {
		date := time.Now().Format(time.DateTime)
		file := fileWithLineNum()
		fullMsg := fmt.Sprintf(msg, data...)
		// 输出到标准输出: date, db, file, msg
		fmt.Printf(l.errStr+"\n", date, l.database, file, fullMsg)
	}
}

// Trace 记录 SQL 执行信息（成功/慢 SQL/错误）
func (l *logger) Trace(ctx context.Context, begin time.Time, fc func() (string, int64), err error) {
	// Silent 模式不输出任何日志
	if l.LogLevel <= loger.Silent {
		return
	}

	// elapsed 为 SQL 执行耗时
	elapsed := time.Since(begin)
	// 按错误/慢 SQL/普通 SQL 分支处理
	switch {
	case err != nil && l.LogLevel >= loger.Error && (!errors.Is(err, loger.ErrRecordNotFound) || !l.IgnoreRecordNotFoundError):
		// 从回调取出 SQL 文本与影响行数
		sql, rows := fc()
		// timer 为耗时的毫秒值（浮点便于输出 3 位小数）
		timer := float64(elapsed.Nanoseconds()) / 1e6
		// file 为调用位置
		file := fileWithLineNum()
		date := time.Now().Format(time.DateTime)

		// 控制台输出（若开启）
		if l.console {
			rowsStr := "-"
			if rows != -1 {
				rowsStr = fmt.Sprintf("%v", rows)
			}
			// 错误模板保留原始错误文本，便于定位约束冲突、缺失字段等数据库问题。
			fmt.Printf(l.traceErrStr+"\n", date, l.database, rowsStr, timer, file, err, sql)
		}
		// OTel 结构化日志同样保留错误诊断，不以固定的 error 字符串替换。
		l.handleLog(ctx, loger.Error, file, sql, err.Error(), elapsed)

	case elapsed > l.SlowThreshold && l.SlowThreshold != 0 && l.LogLevel >= loger.Warn:
		// 从回调取出 SQL 文本与影响行数
		sql, rows := fc()
		// slowLog 为慢 SQL 标记文本
		slowLog := fmt.Sprintf("SLOW SQL >= %v", l.SlowThreshold)
		// timer 为耗时的毫秒值（浮点便于输出 3 位小数）
		timer := float64(elapsed.Nanoseconds()) / 1e6
		// file 为调用位置
		file := fileWithLineNum()
		date := time.Now().Format(time.DateTime)

		// 控制台输出（若开启）
		if l.console {
			rowsStr := "-"
			if rows != -1 {
				rowsStr = fmt.Sprintf("%v", rows)
			}
			// 慢查询日志分别输出阈值提示与 SQL，耗时按毫秒展示。
			fmt.Printf(l.traceWarnStr+"\n", date, l.database, rowsStr, timer, file, slowLog, sql)
		}
		// OTel 日志的结果字段记录慢查询阈值提示。
		l.handleLog(ctx, loger.Warn, file, sql, slowLog, elapsed)

	case l.LogLevel == loger.Info:
		// 错误和慢 SQL 已由前面的分支处理，文件过滤只减少普通成功日志。
		// 先匹配来源，再调用 fc，命中时跳过 SQL 格式化、身份读取和远程序列化。
		file := fileWithLineNum()
		if err == nil && l.ignoresFile(file) {
			return
		}
		// 从回调取出 SQL 文本与影响行数
		sql, rows := fc()
		// timer 为耗时的毫秒值（浮点便于输出 3 位小数）
		timer := float64(elapsed.Nanoseconds()) / 1e6
		date := time.Now().Format(time.DateTime)

		// 控制台输出（若开启）
		if l.console {
			rowsStr := "-"
			if rows != -1 {
				rowsStr = fmt.Sprintf("%v", rows)
			}
			// 成功日志输出行数、毫秒耗时、调用位置与 SQL。
			fmt.Printf(l.traceStr+"\n", date, l.database, rowsStr, timer, file, sql)
		}
		// OTel 日志使用固定成功标记，不扩展请求或身份字段。
		l.handleLog(ctx, loger.Info, file, sql, ResultSuccess, elapsed)
	}
}

// handleLog 组装 SQL 操作日志，从活动 span 和显式读取器分别提取追踪信息与可信身份。
func (l *logger) handleLog(ctx context.Context, level loger.LogLevel, path, smt, result string, elapsed time.Duration) {
	// log 为结构化日志内容，字段名保持相对稳定便于下游解析
	logData := &OperationLogger{
		Database:  l.database,
		Statement: smt,
		Result:    result,
		Path:      path,

		Duration: uint64(elapsed.Microseconds()),

		Level: levelConvertValue(level),
		Type:  l.databaseType,
	}

	// 从当前 SQL 执行上下文提取链路信息，不解析原始追踪头或使用入站快照。
	spanCtx := trace.SpanFromContext(ctx).SpanContext()
	if spanCtx.IsValid() {
		logData.TraceId = spanCtx.TraceID().String()
		logData.ParentId = spanCtx.SpanID().String()
	}

	// 未接入读取器时保留空身份；即使存在明文身份头也不能据此补值。
	if l.identityReader != nil {
		i := l.identityReader(ctx)
		// 只投影原有五项身份，不附加 API 入口、Invoke 信息或身份集合。
		logData.UserId = i.UserId
		logData.AppId = i.AppId
		logData.TenantId = i.TenantId
		logData.ServiceAppId = i.ServiceAppId
		logData.ServiceInstanceId = i.ServiceInstanceId
	}

	l.emitOTelOperationLog(ctx, level, logData)
}

// emitOTelOperationLog 将操作日志写入全局 OTel 日志管线，并沿用当前上下文的链路关联。
func (l *logger) emitOTelOperationLog(ctx context.Context, level loger.LogLevel, logData *OperationLogger) {
	if logData == nil {
		return
	}

	otelLogger := global.Logger("gormx")

	var record log.Record
	record.SetTimestamp(time.Now())
	record.SetSeverity(convertOTelSeverity(level))
	record.SetSeverityText(convertOTelSeverityText(level))

	// 日志正文使用结构化 JSON；序列化失败时仅保留 SQL 文本。
	if b, err := json.Marshal(logData); err == nil {
		record.SetBody(attribute.StringValue(string(b)))
	} else {
		record.SetBody(attribute.StringValue(logData.Statement))
	}

	// 常用检索字段同时写入 OTel attributes，身份属性只在有值时添加。
	record.AddAttributes(
		attribute.String("log_type", "operation"),
		attribute.String("database", logData.Database),
		attribute.String("statement", logData.Statement),
		attribute.String("result", logData.Result),
		attribute.String("path", logData.Path),
		attribute.Int64("duration", int64(logData.Duration)),
		attribute.Int64("db_type", int64(logData.Type)),
	)
	if logData.UserId != "" {
		record.AddAttributes(attribute.String("user_id", logData.UserId))
	}
	if logData.AppId != "" {
		record.AddAttributes(attribute.String("app_id", logData.AppId))
	}
	if logData.TenantId != "" {
		record.AddAttributes(attribute.String("tenant_id", logData.TenantId))
	}

	otelLogger.Emit(ctx, record)
}

// convertOTelSeverity 将 GORM 日志级别映射为 OTel 严重程度。
func convertOTelSeverity(level loger.LogLevel) log.Severity {
	switch level {
	case loger.Error:
		return log.SeverityError
	case loger.Warn:
		return log.SeverityWarn
	case loger.Info:
		return log.SeverityInfo
	default:
		return log.SeverityUndefined
	}
}

// convertOTelSeverityText 提供与 OTel 严重程度对应的可读文本。
func convertOTelSeverityText(level loger.LogLevel) string {
	switch level {
	case loger.Error:
		return "ERROR"
	case loger.Warn:
		return "WARN"
	case loger.Info:
		return "INFO"
	default:
		return ""
	}
}

// fileWithLineNum 在有限栈深度内寻找 SQL 的直接来源，跳过 GORM 核心和驱动内部帧。
// 保留测试文件以便验证真实调用链；未知来源返回空值，不据此过滤日志。
func fileWithLineNum() string {
	for i := 2; i < 15; i++ {
		_, file, line, ok := runtime.Caller(i)
		if !ok {
			return ""
		}
		gormInternal := strings.Contains(file, "gorm.io/gorm") || strings.Contains(file, "gorm.io/driver/")
		if !gormInternal || strings.HasSuffix(file, "_test.go") {
			return file + ":" + strconv.FormatInt(int64(line), 10)
		}
	}
	return ""
}

// levelConvertValue 保持既有操作日志的数值级别，不直接使用 GORM 或 OTel 枚举值。
func levelConvertValue(level loger.LogLevel) uint32 {
	switch level {
	case loger.Info:
		return 1
	case loger.Warn:
		return 2
	case loger.Error:
		return 3
	default:
		return 0
	}
}
